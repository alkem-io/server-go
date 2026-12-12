# Imported service code

Four directories under `cmd/file` were imported from other Alkemio repositories.
They are adapted to this repository, not rewritten. Imported code is not a
template for new packages.

## Provenance

| Directory | Upstream | Upstream commit | Licence |
|---|---|---|---|
| `file-service` | [alkem-io/file-service](https://github.com/alkem-io/file-service) | `a6aa527d508c6ec1bec74588611a75c92e6057f3` | EUPL-1.2 (`file-service/LICENSE`) |
| `wopi-service` | [alkem-io/wopi-service](https://github.com/alkem-io/wopi-service) | `3338de4283fa6f40685601e4d6f1a74b5322ada3` | EUPL-1.2 (declared in `wopi-service/openapi.yaml`; the tree has no LICENSE file) |
| `replication` | [alkem-io/file-backup-service](https://github.com/alkem-io/file-backup-service) | `e1f7f37a3c0eeb78dc149487793898e889c8a7f4` | EUPL-1.2 (`replication/LICENSE`) |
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

## What is kept as source only

`file-service` and `replication` keep their own Go modules
(`github.com/alkem-io/file-service`, `github.com/alkem-io/file-backup-service`)
and their own `.golangci.yml`. Nothing in the root module imports them, and the
root `Dockerfile` and `Makefile` do not build them. The root `go build ./...`,
tests and coverage therefore do not cover these two directories. Each has its
own `Makefile` for building and testing it on its own.

The file container does its own blob replication
(`internal/app/file_replication.go`); it does not use the `replication` module.
