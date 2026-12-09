# Imported service code

`cmd/collaboration` was imported from the Alkemio collaboration service and
adapted in place. It is not a re-implementation. Imported code is not a
template for new packages.

## Provenance

| Directory | Upstream | Upstream commit | Licence |
|---|---|---|---|
| `cmd/collaboration` | [alkem-io/collaboration-service](https://github.com/alkem-io/collaboration-service), branch `004-native-collab-previews` ([pull request #38](https://github.com/alkem-io/collaboration-service/pull/38)) | `f3d69b56f3e36f5f095c3b9cc0b2590fc245818e` | EUPL-1.2 (declared in `openapi.yaml`) |

This repository is EUPL-1.2 as well; see [LICENSE](../../LICENSE).

## What was kept

The WebSocket protocol, the Yjs room engine, and the native whiteboard PNG
preview pipeline.

## What was changed on import

- The service has no `go.mod` of its own. It is part of the root module, under
  the import path `github.com/alkem-io/server-go/cmd/collaboration/...`.
- Document metadata is stored in the shared PostgreSQL database
  (`METADATA_STORE=postgres`).
- Saved content and previews are stored through the file container
  (`cmd/file`).
- The handshake uses the actor that the gateway admitted. Core answers the
  document privilege checks for that actor; the service does not admit the
  identity a second time.
- The root `Dockerfile` and `Makefile` build the binary
  (`alkemio-collaboration`).

See [README.md](README.md) and
[docs/files-and-documents.md](../../docs/files-and-documents.md).
