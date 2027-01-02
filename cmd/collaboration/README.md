# Alkemio Collaboration Service

Real-time collaboration backend for the Alkemio platform: one Go service over
one CRDT protocol (Yjs). It replaces both `collaborative-document-service`
(memos) and `whiteboard-collaboration-service` (whiteboards):

- **Memos** are a `Y.XmlFragment` (TipTap/ProseMirror binding).
- **Whiteboards** are an id-keyed `Y.Map` scene (Excalidraw). Concurrent edits
  to different properties of one element merge, instead of the last write
  replacing the whole element.

Transport is raw WebSocket with y-protocols (sync and awareness) at
`wss://<host>/collab/<documentId>`. Fan-out, persistence and auth sit behind
ports with selectable adapters.

The supported Alkemio deployment is a single instance: the in-process hub
(`HUB_MODE=inmemory`), room metadata in the core PostgreSQL database
(`METADATA_STORE=postgres`), durable content in the file container
(`CHECKPOINT_STORE=file-service`), and `header` authentication with
authorization asked of core. Redis fan-out together with
`CHECKPOINT_STORE=file-service` is refused at start-up, because nothing decides
which instance owns a document's saved state.

The settings, authorization, persistence and previews are described in
[docs/files-and-documents.md](../../docs/files-and-documents.md#the-collaboration-service).
The origin of this code is recorded in [IMPORTED.md](./IMPORTED.md).

## Architecture

Ports and adapters:

```
cmd/server/                     # boot, private listener
internal/
├── app/                        # adapter wiring
├── config/                     # environment configuration
├── domain/
│   ├── model/                  # documents, identities, control messages, errors
│   ├── port/                   # MetadataStore, Auth, AuthZ, Contributor, PreviewFiles
│   └── service/                # rooms, presence, lifecycle, limits, previews
└── adapter/
    ├── inbound/
    │   ├── ws/                 # WebSocket + y-protocols sync and awareness
    │   └── http/               # /healthz, /metrics, private read routes
    └── outbound/
        ├── hub/redis/
        ├── metadatastore/{inmemory,postgres}/
        ├── persistence/{inprocess,fileservice,metapointer}/
        └── auth/{open,header,authzeval}/
```

The CRDT core (`github.com/antst/go-yjs`, pure Go) is a dependency of the root
Go module. `cmd/collaboration` holds no `go.mod` of its own.

In the Alkemio deployment the handshake uses the actor that ForwardAuth
admitted at the gateway. Core uses that actor for the document privilege
verdict, without another identity admission.

## Quick start

Run these from `cmd/collaboration`:

```bash
make build        # build ./bin/collaboration-service
# HUB_MODE and CHECKPOINT_STORE are mandatory and have no default, so
# `make run` alone fails by design. This is the test and local fixture:
# not durable, open auth, never a deployment.
HUB_MODE=inmemory CHECKPOINT_STORE=inline make run
make test         # race-enabled unit tests + coverage summary
make lint         # golangci-lint
```

Configuration is by environment variables; see [.env.example](./.env.example).
The root `Makefile` and `Dockerfile` build the deployed binary,
`alkemio-collaboration`.

## Endpoints

| Path | Purpose |
|---|---|
| `GET /healthz` | Process-alive probe. It does not check any backend. |
| `GET /metrics` | Prometheus scrape. |
| `GET /collab/{documentId}` | WebSocket collaboration, one document per connection. |

A private listener is always on. It defaults to `127.0.0.1:4016`.
`MEMO_MARKDOWN_ADDR` changes the bind address only: it must be a private or
loopback IP, on a port different from `PORT`. Among its routes are the saved
reads:

| Path | Returns |
|---|---|
| `GET /internal/memos/{id}/markdown` | The saved memo as Markdown. |
| `GET /internal/memos/{id}/html` | The saved memo as HTML. |
| `GET /internal/whiteboards/{id}/pdf` | The saved scene as a one-page PDF. |

A saved read loads one saved snapshot and answers with
`Cache-Control: no-store`. It neither joins a room nor writes a file. Saved
reads run concurrently, each until its caller cancels the request. The private
listener has no application authentication or authorization: do not route it
publicly.

## Previews

The service produces previews from saved state. The first changed, successful
save opens a five-second window; at its end the worker takes the latest saved
revision. Releasing a room also submits a final revision that has not been
published yet. The worker publishes one 1800×720 PNG for a whiteboard or one
Markdown file for a memo. The preview file is created once in the document's
own bucket; later previews replace its content at the same file id.

## License

EUPL-1.2. See [LICENSE](../../LICENSE).
