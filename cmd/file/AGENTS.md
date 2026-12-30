# AGENTS.md — File (`cmd/file`)

Read the root [AGENTS.md](../../AGENTS.md) first; its rules apply here. This page lists what differs.
[IMPORTED.md](IMPORTED.md) is the record of where each directory came from.

## What is in this directory

| Path | Module | Built into the File binary | Checked by |
|---|---|---|---|
| `*.go` here | root | it is the binary (`/bin/alkemio-file`) | root `make lint`, `make test`, `make vips-check` |
| `wopi-service/` | root | yes, mounted when `WOPI_COLLABORA_URL` is set | the same |
| `trust-gateway/` | root | yes, with the `vips` tag and a `TRUST_GATEWAY_*` setting | the same; `trust-gateway/e2e/` is excluded from the root test runs |
| `file-service/` | its own `go.mod` | no, kept as source | its own `Makefile`, run from that directory |
| `replication/` | its own `go.mod` | no, kept as source | its own `Makefile`, run from that directory |
| `memo-fonts/` | — | fonts for memo PDFs | — |

## What differs from the rest of the repository

- **Imported code is adapted, not rewritten.** In `wopi-service` and `trust-gateway` the protocol and
  transport code is the import; the adapters behind it use this repository's `file` and `blob` tables and ask
  Core for authorization. Keep changes small and in the style of the file you are in. None of the four
  directories is a template for new packages.
- **Check which module you are in.** The root `go build ./...`, tests, coverage and CI do not cover
  `file-service/` and `replication/`. A change there is built and tested from inside that directory, and a
  green root build says nothing about it. The File binary does its own blob replication
  (`internal/app/file_replication.go`); it does not use the `replication` module.
- **libvips.** The File binary needs CGO and the `vips` build tag. Without them `go build ./...` compiles the
  untagged files only, so code behind the tag is not checked. Run `make vips-check` from the repository root
  after changing this directory.
- **Own configuration packages.** The sub-services keep their own `config` packages (root rule 9 names the
  exception). Do not read environment variables anywhere else.
- **Authorization is asked of Core.** File takes the gateway actor's file verdict from Core at
  `POST /internal/authz/file`, and a Matrix media request's from `/internal/matrix/media/read`, `admit`,
  `complete` or `config`. The trusted internal WOPI token route (`/internal/wopi/token`)
  issues a token with the actor and editor mode supplied by Core at open. Saves require a valid write
  token. Access-change events recheck live tokens through Core's batch verdict
  (`POST /internal/authz/live-access`). Renames require `UPDATE` on the document, checked via
  `POST /internal/authz/entity`.
- **`openapi.yaml` files are generated**, not written: the `openapi` target of the `Makefile` in
  `file-service/`, `replication/` and `wopi-service/` runs `apispec` over its routes and handler code, tuned by
  the `apispec.yaml` beside it (`file-service` pins its `apispec` version; the other two need `apispec` on
  `PATH`). `trust-gateway/` has no generated specification. The request and response types define the
  schemas, whichever file declares them. After a change to a route, a handler, one of those types or
  `apispec.yaml`, regenerate; do not edit `openapi.yaml` by hand. The root drift check does not regenerate
  these files, so a stale one is not caught there.
- **The sub-service `Makefile`s and `.githooks` came with the imports.** For the directories in the root
  module, the root gates decide where the two disagree.

[docs/files-and-documents.md](../../docs/files-and-documents.md) describes uploads, reads, images, office
editing and signing.
