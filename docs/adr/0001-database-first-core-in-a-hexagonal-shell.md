# 0001. Database-first core in a hexagonal shell

- **Status:** proposed
- **Date:** 2026-12-11
- **Decided by:** to be named by the maintainer
- **Retroactive:** yes, the choice was already in the code on 2026-12-09, when the code arrived in this
  repository

## Context

The server was built with its authorization, its entity creation and many of its invariants inside
PostgreSQL, and with the Go code arranged as ports and adapters around that. No record of the choice was
written at the time. This record states the design as it is built so that later decisions have something
to refer to.

At commit `6af39e6` the database side holds 153 SQL functions and 65 triggers (the count the `sql-objects`
gate reports), a native authorization extension and the seed rows that declare the rules. Of the 664 named
queries, 238 call a schema function and 91 call an authorization function.

### Why

The design serves three goals. They were stated on 2026-12-11, after the fact, and the maintainer confirms
them before this record is accepted:

1. **Always correct.** An authorization verdict is computed from the rows as they are in the transaction
   that asks. A rule in the database applies whichever Go path reaches it.
2. **Never stale.** The rules and an actor's access are not copied out of the database, so there is nothing
   to invalidate and nothing that can lag behind a change.
3. **As fast as possible at run time, with a small resource footprint.** A read filters by access inside
   the statement that fetches the rows, without a second round trip, a separate service or a cache to keep
   warm.

One bounded exception to the second goal exists today: Core keeps each file-read verdict for 10 seconds
(`internal/app/file_access.go`), so a revoked reader can still read a file for up to that long.

## Decision

PostgreSQL is part of the core of this server, not a replaceable store behind it. Authorization, entity
creation and the invariants that must hold for every writer live in the database. Everything else lives in
Go, in a ports-and-adapters layout, and every other service is a replaceable adapter.

## Alternatives considered

Not recorded at the time. The reasons below follow from the three goals; they are reasoning, not
measurements, and the maintainer corrects them where the original reasoning differed.

- **All rules in Go, with PostgreSQL as a plain store.** Go would have to load the facts a verdict depends
  on before deciding, which costs round trips, or keep them in memory, which can go stale. A writer that
  bypasses the Go path would bypass the rules.
- **Authorization in a separate service that the server calls.** It adds a network hop to every decision
  and a process to run, and it holds a copy of the facts that has to be kept current.
- **Authorization in Go, with the database enforcing only structural constraints.** A list read could not
  filter by access inside the statement; it would fetch rows and discard them, or ask again per row.

## Consequences

- A rule in the database holds for every writer and every query, whichever Go path reaches it.
- PostgreSQL, at the version that carries the native extension, is a fixed dependency. It cannot be swapped.
- The Go interfaces to the database are not a seam for replacing it. A stand-in behind them proves Go
  orchestration only.
- Changes to the authorization rules and the evaluator are reserved to the maintainer (rule 5 in
  `AGENTS.md`).

### Effect on the feedback loops

The three goals are about the running system. Their price is paid at delivery time:

- Behaviour that depends on a database rule can be proven only against a real PostgreSQL.
- Run with no service, the application layer's own tests take under one second and cover 25.8% of that
  layer. The rest of its proof needs a database.
- The cost of that proof depends on how cheaply a test gets a database. Today each test creates and migrates
  its own, at about 0.7 seconds; a clone of a prepared database takes about 0.08 seconds.
- The constitution makes fast, deterministic feedback a mandatory goal as well. The two are reconciled by
  making the database cheap to test against, not by moving the rules out of it.
