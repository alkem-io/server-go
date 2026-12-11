# Imported service code

Two directories under `cmd/file` were imported from other Alkemio repositories.
They are adapted to this repository, not rewritten. Imported code is not a
template for new packages. Two more upstream repositories are recorded here
because code in this repository was ported from them, though their source trees
are no longer kept here.

## Provenance

| Directory | Upstream | Upstream commit | Licence |
|---|---|---|---|
| `file-service` (tree removed) | [alkem-io/file-service](https://github.com/alkem-io/file-service) | `a6aa527d508c6ec1bec74588611a75c92e6057f3` | EUPL-1.2 (the upstream repository's licence) |
| `wopi-service` | [alkem-io/wopi-service](https://github.com/alkem-io/wopi-service) | `3338de4283fa6f40685601e4d6f1a74b5322ada3` | EUPL-1.2 (declared in `wopi-service/openapi.yaml`; the tree has no LICENSE file) |
| `replication` (tree removed) | [alkem-io/file-backup-service](https://github.com/alkem-io/file-backup-service) | `e1f7f37a3c0eeb78dc149487793898e889c8a7f4` | EUPL-1.2 (the upstream repository's licence) |
| `trust-gateway` | [alkem-io/trust-gateway](https://github.com/alkem-io/trust-gateway) | `b8c0f1e42c46444ab66b7756f536fcd755d08469` (tag `v0.2.2`) | EUPL-1.2 (the upstream repository's licence; the tree at this tag has no LICENSE file) |

This repository is EUPL-1.2 as well; see [LICENSE](../../LICENSE).

## What is part of the file binary

`wopi-service` and `trust-gateway` have no `go.mod`. They belong to the root
module, under the import path `github.com/alkem-io/server-go/cmd/file/...`.
The file binary (`cmd/file`) runs both as libraries:

- The WOPI service is mounted when `WOPI_COLLABORA_URL` is set
  (`wopi-service/wopi/wopi.go`).
- The trust gateway is mounted when a `TRUST_GATEWAY_*` setting is present and
  the binary is built with the `vips` tag (`trust-gateway/alkemio/mount.go`).

Their protocol and transport code is the imported code. The adapters behind it
are replaced: storage uses this repository's `file` and `blob` tables, and
authorization is asked of core. See
[docs/files-and-documents.md](../../docs/files-and-documents.md).

The trust gateway's black-box suite in `trust-gateway/e2e/` targets the
upstream standalone image. The root `Makefile` excludes it from the test runs.

## What is no longer kept as source

`file-service` and `replication` were kept as separate Go modules that nothing in
the root module imported and no build, test or CI job entered. Their trees were
removed; the commits in the table above are where to read them. The file binary's
own code was ported from them: uploads, storage and serving live in `cmd/file`
and `internal/`, and the file container does its own blob replication
(`internal/app/file_replication.go`). The importer's tests keep the one upstream
file they read, the legacy ledger DDL, at
`cmd/importer/files/testdata/legacy_ledger.up.sql`.
