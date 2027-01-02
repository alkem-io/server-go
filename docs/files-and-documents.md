# Files and collaborative documents

This page describes how the server stores and serves files, and how it backs the three kinds of editable document: office files edited through WOPI, and whiteboards and memos edited through the real-time collaboration service.

Three processes take part:

| Process | Source | Role |
|---|---|---|
| core | `cmd/core` | Owns the database rules: authorizes every file read and write, issues upload tokens, opens document sessions, records signatures. |
| file container | `cmd/file` | Receives uploads, serves downloads, replicates blobs to storage targets, processes images, mounts the WOPI service and the trust gateway. |
| collaboration service | `cmd/collaboration` | Real-time editing of whiteboards and memos over WebSocket, and server-side previews of both. |

All three share one PostgreSQL database (`db/schema.sql`). The file container and the collaboration service hold no authorization rules of their own: they ask core.

## Data model

The storage tables are in section 3 of `db/schema.sql`; `document` and `access_tokens` are in section 5, `attestation` in section 10.

| Table | What a row is |
|---|---|
| `storage_bucket` | The storage-administration unit of one entity: allowed MIME types, maximum file size, optional byte quota. |
| `file` | One logical file: id, bucket, content hash, MIME type, size, name, creator, owner. |
| `blob` | Immutable stored bytes, keyed by the SHA-256 of the stored content. |
| `storage_target` | One configured place blobs are stored (`fs` or `s3`). |
| `blob_replica` | The replication ledger: one row per blob and target, `pending`, `present` or `failed`. |
| `document` | An editable document: its type, its current content file and its preview file. |
| `access_tokens` | WOPI access tokens issued by the file container. |
| `attestation` | A signed statement about an entity, of a kind declared as an `attestation` row in `trust`. This page covers document signatures (`trust.content_signature`), including a pending signing attempt; a virtual contributor's model card (`trust.agent_model_card`) is read from the same table. |

### Files, buckets and references are not entities

Spaces, posts, users and documents are *entities*: rows of the `entity` table with their own place in the authorization tree. Files, buckets and file references are not. They carry no policy of their own.

- A **bucket** is a `storage_bucket` row keyed by the entity that owns it. It limits what may be stored (types, size, quota) and nothing else. Reading a file never goes through its bucket.
- The bucket of any entity is the nearest ancestor, itself included, that has a `storage_bucket` row. The SQL function `entity_bucket()` computes it.
- A new bucket copies its allowed types and maximum size from the defaults of its owner's entity type (`default_allowed_mime` and `options.storage.default_bucket` in `db/seed/types/entity_type_config.tsv`). The seed sets 15 MiB for most types and 50 MiB for chat rooms. A later change to a type default does not reach existing buckets.
- A **file** has exactly one owner, `file.owner_entity_id`: the entity it is attached to. It is `NULL` until the first attachment. A file always lives in the bucket of its owner; a trigger refuses a link to a file in another bucket (error code `AKF01`).
- A **file reference** is a column or row that points at a file. The owner uses the file in one of these slots:

| Slot | Stored in |
|---|---|
| `avatar`, `banner`, `banner_wide`, `card` | `profile.*_file_id` |
| `gallery` | `gallery_item.file_id` |
| `attachment` | `file.owner_entity_id` alone |
| `link` | `link.file_id` |
| `content`, `preview` | `document.content_file_id`, `document.preview_file_id` |
| `media` | `message.media_file_id` (chat attachment) |
| `payload` | `attestation.payload_file_id` (signed PDF) |

### File links in saved content

When a save includes a managed file URL, the server checks that the author can read the source and gives the content holder its own file reference. References the holder already owns keep their IDs. New saves report the file ID when a reference cannot be attached. Template and document copies omit unavailable file references and count the omissions.

The columns that can carry such a URL are listed in `internal/fileref/carriers.tsv`; locators are parsed only by `internal/fileref`. The `check-file-references` gate (part of `make check-gates`) fails a query that writes one of those columns when its Go caller has no file-admission path, unless `tools/gates/file-reference-exempt.tsv` states why.

Run `ops(command: "repair-file-references")` as a platform operations administrator to repair existing content. Keep collaboration editors closed for the duration of the repair. Before starting, wait for the configured collaboration room idle timeout to elapse after the last editor disconnects. It reports changed carriers, placed files and removed references by kind. The message counts report foreign file references by channel. Historical message payloads are append-only.

Set `PUBLIC_BASE_URL` to the same browser origin for Core, collaboration and File so they recognize absolute managed links. File also accepts its existing `WOPI_BASE_URL` when `PUBLIC_BASE_URL` is unset.

Moving a post or a space re-buckets, in the same transaction, the files of the moved subtree whose nearest bucket changed (`MovePostDocumentFiles` in `internal/adapter/postgres/document_post.go`). File ids and URLs stay valid; quota follows the new bucket, and a move whose files the new bucket's quota cannot admit is refused.

### Blobs and content-hash reuse

A blob is immutable. Two identities are kept apart on purpose:

- `blob.content_hash` is the SHA-256 of the stored bytes. It identifies content and verifies bytes.
- `blob.name` is the storage name, 64 lowercase hex characters. Every location is computed from it as `<name[0:2]>/<name[2:4]>/<name>` (`internal/adapter/storage/names.go`) and is never stored.

Separate logical files that hold the same bytes share one blob. Publication inserts the blob with `ON CONFLICT (content_hash)` and keeps the existing name, so an upload of known content is put under that name again and no second copy is stored (`PrepareFileBlob` in `internal/adapter/postgres/queries/file.sql`). Each file row still counts its full size against its own bucket quota.

Saving new content for an existing file keeps the file id and points the row at the blob of the new content. The previous blob stays. No code path of the file container erases a blob from a storage target: deleting a file removes the `file` row and clears its references, and the bytes remain.

## The file container

`cmd/file` runs two HTTP listeners. Both accept HTTP/1 and unencrypted HTTP/2.

| Listener | Setting | Callers |
|---|---|---|
| public | `FILE_PORT` (default 4003) | Browsers, through the gateway; which routes carry which identity header is in the [gateway routing table](architecture.md#gateway-routing). |
| internal | `FILE_INTERNAL_ADDRESS` (default `:8443`) | Core and the collaboration service inside the cluster. It trusts its callers, so the deployment keeps it off public routing. |

Public routes:

| Route | Purpose |
|---|---|
| `GET /live`, `GET /health` | Liveness; readiness (database and every enabled storage target reachable). |
| `GET /api/files/{file}` | Download. |
| `PUT /api/storage/{bucket}/files` | Browser upload with an upload token. |
| `GET /api/private/rest/storage/file/by-reference` | Chat attachment by its media id (`GET` and `HEAD`). |
| `GET /api/private/rest/document/{id}/pdf` | PDF of a document. |
| `/wopi/*` | WOPI protocol, when WOPI is configured. |
| Matrix media routes | Download, thumbnail, config and upload for chat media (`internal/adapter/http/matrix_media.go`). |
| Trust gateway callback | The signing provider's return route, when a signer is mounted. |

Internal routes (`cmd/file/legacy_routes.go`, `cmd/file/ingest.go`, `cmd/file/signature.go`):

| Route | Purpose |
|---|---|
| `POST /internal/file`, `POST /internal/file/copy` | Create or copy a file. |
| `GET /internal/file/{id}/meta`, `GET /internal/file/{id}/content` | Read a file's metadata or bytes. |
| `GET /internal/blob/{hash}/content` | Read a blob by content hash. With `?size=<level>&mime=<image type>`, the cached copy at that level of an image the caller verified to be of that type, its type in `Content-Type`; `400` for an unknown level or a type that is not an image. |
| `GET /internal/blob/{hash}/search-text?mime=` | The text of a stored PDF, CSV, RTF, OOXML or OpenDocument file, for the search index (`cmd/file/document_search_text.go`). `415` for another type, `413` for a source over 15 MiB. |
| `PUT /internal/file/{id}/content`, `PATCH /internal/file/{id}`, `DELETE /internal/file/{id}` | Replace content, update, delete. |
| `POST /internal/file/content-batch` | Read several files in one call, within a byte budget. |
| `POST /internal/wopi/token`, `GET /internal/wopi/health` | Issue a WOPI token; WOPI readiness. |
| `POST /internal/wopi/documents/{id}/refresh-preview` | Queue an office preview refresh. |
| `POST /internal/document/{id}/signature`, `POST /internal/file/{id}/verification` | Start a signing journey; verify a PDF's signatures. |
| `GET /metrics`, `GET /internal/debug/vars` | Prometheus metrics; expvar counters and each target's circuit state (`cmd/file/legacy_metrics.go`). |

`alkemio-file sweep-dims` runs the image-dimension repair pass once and exits; with no argument or `serve` the binary serves. Before serving, it runs one MIME-repair scan: a file stored as `application/zip`, `application/octet-stream` or `text/plain` whose name has an office extension and whose bytes are a ZIP gets that office type (`internal/app/file_repairs.go`).

Start-up fails when a required setting is missing, when the database is unreachable, when no storage target is enabled, or when an enabled target cannot be opened and written to.

### Storage targets

Each enabled `storage_target` row is one replica location. Core's bootstrap inserts the targets listed in `core.bootstrap.storage_targets` or in the JSON file named by `FILE_STORAGE_CONFIG`, and leaves an existing row of the same name unchanged (`internal/bootstrap/bootstrap.go`). There is no primary: every target is an equal replica and a reader may use any of them. `priority` (lower first), then `name`, gives the read and first-write order.

| `kind` | `endpoint` | `bucket` | Credentials |
|---|---|---|---|
| `fs` | Absolute directory path | unused | none |
| `s3` | S3 endpoint | required | Entry for the target name in `FILE_STORAGE_CREDENTIALS` |

`FILE_STORAGE_CREDENTIALS` is a JSON object keyed by target name with `access_key`, `secret_key`, `region` and `sse`. `sse` must be stated for every S3 target: `true` requests SSE-S3 on every put, `false` sends none. An unknown `kind` or a missing field fails start-up and names the target.

At start-up the container writes a probe object to each target under a reserved `_preflight` prefix, so an unwritable target stops the container instead of failing every later write.

### Replication

The write path and the background replication share the `blob_replica` ledger (`internal/app/file_replication.go`):

1. Before the first put, the blob row and one `pending` ledger row per enabled target are committed.
2. The bytes are put on the first target, in read order, that accepts them. Each attempt is recorded before its put starts.
3. The `file` row, the blob's `committed` flag and the accepting target's `present` mark are committed in one transaction.
4. A replication pass, every `FILE_REPLICA_INTERVAL`, copies each due blob from any present replica to the targets that lack it. It verifies size and hash of the source before publishing.

A pass claims due ledger rows page after page until none is due, and copies with 8 workers. A row stops being retried after 8 attempts. A target that fails 5 puts in a row is skipped for one minute. A pass also adds ledger rows for a target that was enabled after a blob was written.

### Local cache and staging

`FILE_CACHE_DIR` holds two directories, neither of which counts as durable storage. Both are swept every `FILE_CACHE_RECONCILE_INTERVAL` (`shared.file_cache.reconcile_interval`, default 5 minutes):

- `stage/` holds upload bytes while they are hashed and processed. Stages left by a crashed process are removed once older than the platform's staging grace, when the platform declaration `file_processing.stage_cleanup` is `after_grace` (the seeded value).
- `cache/` holds verified copies of blobs and image variants, bounded by `FILE_CACHE_BYTES`. An entry is evicted after `file.cache.max_residence` (default 7 days) or when the ledger no longer names it. Bytes read from a target are checked against the blob's size and hash before they enter the cache or reach a client. Entries found on disk at start-up are re-verified against the ledger.

## Uploading a file

An upload is two steps: core authorizes it and signs a token; the browser sends the bytes straight to the file container.

### 1. Request an upload token

The GraphQL mutation `requestUpload` (`internal/adapter/graphql/schema/files.graphql`, `internal/app/upload_requests.go`) takes the owner entity, the MIME type, the size and an action, and `onBehalfOf` for an upload made acting as another actor:

| Action | Meaning | Privilege checked on the owner |
|---|---|---|
| `CREATE_AND_ATTACH` | New file, attached to a slot of the owner on completion. | `UPDATE` for `avatar`, `banner`, `banner_wide`, `card`, `gallery`; `FILE_UPLOAD` for `attachment` and `inline`. |
| `REPLACE_CONTENT` | New content for an existing office document. | `UPDATE` |
| `STAGE_MEDIA` | Chat media; issued only through the Matrix media path, never by `requestUpload`. | `FILE_UPLOAD` |

An owner the caller can neither read nor write answers not found; one the caller can read but not write answers forbidden. Holding the checked privilege is enough without `READ`: an actor granted `FILE_UPLOAD` on the platform can upload there without being able to read it. Anonymous callers are refused.

Core then computes the limits it will sign:

- the allowed types are the types of the upload flow that the bucket also allows, and must contain the requested type;
- the maximum size is the smaller of the flow limit and the bucket's `max_file_size`;
- the bucket quota must have room for the requested size. A replacement is charged only for growth.

For an image slot the token also carries the platform's size and aspect-ratio constraints for that slot (`options.visual_constraints` of the platform type in the seed).

The answer is the token, the upload URL `/api/storage/<bucket>/files`, the expiry, the maximum size and the allowed types.

### 2. The upload token

The token is a compact JWS signed with Ed25519 (`alg` `EdDSA`, `typ` `alkemio-upload+jwt`, a `kid` naming the key). Core signs with `UPLOAD_KEY_ID` / `UPLOAD_PRIVATE_KEY`; the file container verifies locally with `UPLOAD_PUBLIC_KEYS` and makes no call to core. It lives 5 minutes.

Its claims (`internal/app/upload_token.go`) bind the upload completely: the file id (chosen by core before any byte is sent), the bucket, the owner, the requesting, effective and attributed actors, the action, the destination slot, the maximum size, the allowed types and the expiry.

### 3. Send the bytes

`PUT /api/storage/{bucket}/files` with `Authorization: Bearer <token>`. The body is the file; the name comes from the `Content-Disposition` `filename`, or from a UTF-8 percent-encoded `filename*` (`uploadName`). The container (`cmd/file/upload.go`, `internal/app/file_upload.go`):

1. Verifies the token and checks expiry at request start. The path bucket must equal the token's.
2. Refuses a declared `Content-Length` above the token's maximum and a declared type outside the allowed list, before staging anything.
3. If a file with the token's id already exists for this uploader, returns it without reading the body (`reused: true`). A retry with the same token is therefore safe.
4. Stages the body on local disk while hashing it. The real type is detected from the first 3072 bytes; a ZIP whose office marker lies further in is recognised from its directory. A stalled body is cut after `FILE_UPLOAD_STALL_TIMEOUT` (default 30 s).
5. Normalizes or measures images (see below) and checks the detected type and the final size against the token again.
6. For an image slot, checks the measured dimensions against the slot's constraints.
7. Publishes: puts the blob on a storage target, then in one transaction re-checks the quota, inserts the `file` row under the token's file id and, for `CREATE_AND_ATTACH`, writes the reference and the file's owner.

| Status | Meaning |
|---|---|
| `201` | File created. |
| `200` | Content replaced, or an already published file returned. |
| `400` | Invalid upload. |
| `401` | Missing, invalid or expired token (`invalid_upload_token`). |
| `403` | Token is for another bucket or another flow. |
| `404` | The path bucket is not a UUID. |
| `408` | The body stalled (`upload_stalled`). |
| `409` | Quota exceeded, or the stage outlived its publication deadline. |
| `413` | Larger than the token allows (`file_size_limit`), or an image over the pixel budget (`image_pixel_limit`). |
| `415` | Type not allowed (`file_mime_not_allowed`). |
| `422` | The image could not be processed. |
| `503` | No storage target accepted the bytes. |

The response body is `{id, mime, size, reused}`. Errors are mapped in `internal/adapter/http/file_error.go`.

### Attaching, detaching and deleting

| Mutation | Rule (`internal/app/file_attach.go`, `internal/app/file_delete.go`) |
|---|---|
| `attachFile`, `attachInlineImage` | The caller must be able to read the file and hold the slot's privilege on the owner (the same privileges as in the upload table). The file must be in the owner's bucket. An inline attachment must be an image. |
| `detachFile` | The slot's privilege on the owner. |
| `deleteFile` | The file's creator, or a holder of `FILE_DELETE` on the bucket's owner. A file the caller can neither read nor delete answers not found. A file carried by a document or an attestation answers not found; a chat attachment is refused. Deleting an avatar clears the slot and removes its Matrix avatar link in the same transaction, and marks the rooms that showed it (#481). |

The first attachment sets `file.attachment_state` to `attached`. A background pass in core removes file rows that were never attached once they are older than the platform's `file_staging_grace_seconds` (86400 in the seed). Their blobs stay. The same pass removes the blob rows of aborted uploads: a blob row is prepared before the first put and committed with its file row, an upload is admitted within the staging grace, its admission restarts the blob's age until its transaction ends, and an uncommitted blob row that no file names goes with its replica rows twice the grace after its last prepare or admission. Its bytes stay.

When the last use of a file by its owner ends — its slot is cleared or replaced and nothing else of the owner points at it — the file row is deleted together with its WOPI tokens. The blob stays.

### Listing files

The query `files(resource, includeSubspaces)` is a resource's Storage tab (`internal/app/file_storage_tab.go`, `StorageFiles` in `internal/adapter/postgres/queries/file.sql`). It lists, in upload order, the files whose bucket belongs to the resource or an entity below it (a subspace's only with `includeSubspaces`), each one the caller may read or whose bucket owner the caller holds `FILE_DELETE` on. Document contents and signed PDFs are not listed. A file's `name` is shown only to its uploader or a holder of `FILE_DELETE` on the bucket's owner.

## Reading a file

`GET /api/files/{file}` with optional query parameters:

| Parameter | Meaning |
|---|---|
| `owner` and `slot` | Select one exact occurrence of the file (both or neither). The download then carries that occurrence's name. |
| `size` | An image size level: `small`, `card` or `screen`. |

### How the read is decided

The file container keeps no authorization state. For every download under `/api/files/` it reads the actor from `X-Alkemio-Actor-Id` (exactly one value; the nil UUID means anonymous) and asks core at `POST /internal/authz/file`. Core answers from one SQL function, `authz_file_access` in `db/schema.sql`, which runs inside the same evaluator as every other permission check.

Who may read a file, and what an `owner` and `slot` add, is decided as [Authorization](authorization.md#reading-a-file) describes. An occurrence that does not match denies; more than one match is an ambiguity error.

Core keeps each definitive verdict for 10 seconds per actor, file and occurrence (`internal/app/file_access.go`), so a revoked reader loses access within that time. Errors are never cached.

| Status | Meaning |
|---|---|
| `200`, `206` | Bytes, with `Range` support. |
| `304` | `If-None-Match` names the current content. |
| `400` | Invalid or ambiguous occurrence, or unknown size level. |
| `401` | No single valid actor header. |
| `403` | Denied or no such file (`file_access_denied`); the two are not distinguished. |
| `404` | Authorized, but no storage target holds the bytes. |
| `503` | Core did not answer. A failure to reach core is never treated as a denial or a grant. |

Responses carry an `ETag` derived from the content hash, `Cache-Control: private, no-cache` and `X-Content-Type-Options: nosniff`. HTML, XML-family and web-archive types are sent with `Content-Disposition: attachment`; everything else is `inline` (`internal/adapter/http/file_download_serve.go`).

## Image processing and variants

Image work uses libvips and is compiled only with the `vips` build tag (`internal/adapter/imaging/vips.go`). The container image is built with it. A build without the tag stores images as received and unmeasured (`internal/adapter/imaging/stub.go`).

On upload, types listed in the platform declaration `file_processing.normalize_image_mimes` are re-encoded. The seed lists HEIC, HEIF, WebP, PNG and JPEG.

| Input | Stored as |
|---|---|
| JPEG, HEIC, HEIF | JPEG, quality 82 |
| PNG | PNG |
| WebP | WebP |

Normalization rotates the image upright by its orientation tag and removes metadata. Other image types are stored unchanged and only measured. Width and height are written to `file.content_metadata` as `imageWidth` and `imageHeight`. An image over `IMAGE_PIXEL_BUDGET` (default 100,000,000 pixels) is refused.

Variants are made on read, never on upload. `?size=` selects a level (`internal/app/file_download.go`):

| Level | Limit |
|---|---|
| `small` | 104,960 pixels in total |
| `card` | 562,500 pixels in total |
| `screen` | fits inside 2560 x 1440 |

An image already within the level is served as stored. A variant keeps the format of its source, except BMP, which is served as JPEG, and AVIF, which is served as WebP since the image's libheif decodes AVIF but has no AV1 encoder. SVG is never scaled. Variants are derived from the verified original, kept only in the local cache, and regenerated when evicted; they have no row in the database. Every raster type an upload accepts gets its levels: JPEG, PNG, WebP and GIF in their own format, AVIF as WebP, HEIC and HEIF as the JPEG they are stored as, BMP as JPEG.

The whiteboard and memo renderers read each embedded image at the smallest level whose copy has the pixels the image is drawn at, else as the original (`app.CoveringImageLevel`). An image of unknown size is read at the largest level. The drawn size comes from the output and the image's box: for a whiteboard, the element's box on the 1800 x 720 preview or on the PDF page at 150 DPI, widened to the whole image where a crop shows part of it; for a memo PDF, the image fitted into the A4 text column at 150 DPI. A whiteboard reads at most the `screen` level. An image already within its level is served, and decoded, as stored. The collaboration service decodes in pure Go, in the process that serves live editors, so it takes no raster with more pixels than a screen copy (2560 x 1440). A larger one reaches it only when the File service could not write the level's copy, and is then treated as an unreadable image. An SVG has no levels and has its own limits: it is read as stored up to 16 MiB and rasterised at its own size, which the rasterizer refuses above 16 megapixels or 32,767 pixels on a side, then fitted to 1800 pixels on its longer side. A memo PDF reads the original through libvips when no level covers its box. Neither renderer refuses a raster image for having more than 16 megapixels.

## Documents

A `document` row is an entity. Its `doc_type` decides the editing engine, declared under `options.document_types` of the document type in the seed:

| `doc_type` | Engine | Editable |
|---|---|---|
| `excalidraw` (whiteboard) | `yjs` | yes |
| `richtext` (memo) | `yjs` | yes |
| `office_text`, `office_sheet`, `office_slides` | `wopi` | yes |
| `office_drawing`, `pdf` | `wopi` | no |

`content_file_id` is the current content as an ordinary quota-counted file in the document's bucket, for both engines. `preview_file_id` is its preview file.

The mutation `openDocument` (`internal/app/document_open.go`) requires `READ` on the document; a document the caller cannot read answers not found. It returns a session: kind `WOPI` or `COLLAB`, an editor URL, a token and an expiry. Editing needs `UPDATE_CONTENT` on the document and a writable type; otherwise the session is view-only.

### Office documents: WOPI

The WOPI service lives in `cmd/file/wopi-service` and is mounted in the file container when `WOPI_COLLABORA_URL` is set (`cmd/file/wopi-service/wopi/wopi.go`). It talks to a Collabora Online server and uses the deployment’s `NATS_URL` for access change events. `WOPI_BASE_URL` and `WOPI_TOKEN_SECRET` are then required.

1. Core calls `POST /internal/wopi/token` with the actor, the content file and whether editing is admitted. The service stores an access token in `access_tokens` (valid 8 hours) and builds the editor URL from Collabora's discovery document.
2. The browser loads the editor. Collabora calls back on `/wopi/files/{fileID}` (CheckFileInfo, lock operations, rename) and `/wopi/files/{fileID}/contents` (GetFile, PutFile).
3. Every callback is authenticated by the access token and, unless `WOPI_PROOF_VALIDATION` is `false`, by Collabora's proof-key signature.
4. A save requires a valid write token and uses its actor for draft renewal. A rename also asks Core for `UPDATE`. A denied rename answers 403, and an unavailable verdict answers 503.
5. A save stores the new bytes as a blob and re-points the content file with a compare-and-set on the content the editor last read. A file changed or deleted meanwhile answers a conflict.

The file replicas share the durable `wopi-access-change` consumer (`cmd/file/access_consumer.go`). It rechecks active tokens on access changes through Core's live-access verdict and deletes tokens that lose `READ` or write tokens that lose `UPDATE_CONTENT`. An acknowledged event has committed its token deletions. The consumer connects in the background and retries until the broker answers, so files are served without it. Each time it registers, the container rechecks every stored token once, which covers tokens issued before the consumer existed.

Locks are kept on the document row (`wopi_lock`, `wopi_lock_expires_at`, `wopi_lock_acquired_at`); a lock its editor keeps refreshing stays that editor's however long it is held, and another editor meets a conflict until it is released or expires. Expired tokens and locks are cleaned up in the background.

Replacing an office file from the browser uses `requestUpload` with `REPLACE_CONTENT`, optionally with a new document `displayName`. The new type must be of the same document kind as the current one.

### Office previews

After each save, and after a `REPLACE_CONTENT` upload, the file container queues a preview refresh (`internal/app/file_preview.go`). A worker sends the committed content to Collabora's thumbnail endpoint, receives a PNG and stores it as the document's preview file. Publication is skipped when the content, its version or the preview changed while rendering, or when the document's preview mode is no longer automatic (`SetOfficePreview` in `internal/adapter/postgres/queries/file.sql`), so a preview never describes older content than it claims. Two renders run at a time, the queue keeps every pending request until a renderer takes it. A failed render leaves the previous preview in place. A render that Collabora never answers is ended after 30 minutes, `app.BlobObjectTimeout`, the bound of one object's copy or fetch (the maintainer's decision, 2027-01-02: "(a) reuse 30 minutes for the preview bound (we are talking about collabora, yes?)"): it frees its renderer and fails like any failed render, and the next save or the recovery sweep draws the preview again. At start-up the container renders previews for office documents that have none; that sweep's renders have the same bound.

### PDF of a document

`GET /api/private/rest/document/{id}/pdf` returns a document as PDF, named `<slug>-<UTC date>.pdf`, to an actor with `READ` on it (`internal/app/document_pdf.go`). Each type has one path:

| Type | Path |
|---|---|
| `pdf` | The stored bytes, unchanged. |
| Office types | Converted by Collabora. A spreadsheet is first exported as flat ODF with its page styles set to fit the printable page width (`cmd/file/wopi-service/internal/adapter/outbound/collabora/spreadsheet.go`, #229). |
| Whiteboard | The current scene rendered by the collaboration service on its own one-page PDF, shaped like the board, with the area of an A4 page at 150 DPI (about 2.2 megapixels). |
| Memo | The collaboration service's HTML of the current memo (at most 1,000,000 bytes of state and of HTML), laid out as A4 pages by the file container (`cmd/file/memo_pdf.go`), each image read at the size level its box needs at 150 DPI. |

For a whiteboard or memo, "current" is the open room's state when the document is being edited on the collaboration instance that answers, and the saved state otherwise (`cmd/collaboration/internal/domain/service/saved_projection.go`). Whiteboard and memo PDFs need `COLLAB_INTERNAL_URL`; office PDFs need WOPI. Without the service a type answers 503.

## The collaboration service

`cmd/collaboration` is one Go service for whiteboards and memos. Both are Yjs documents: a memo is a `Y.XmlFragment` (TipTap), a whiteboard is an id-keyed `Y.Map` scene (Excalidraw), so concurrent edits to different properties of one element merge. The CRDT core is a pure Go Yjs implementation.

| Endpoint | Purpose |
|---|---|
| `GET /collab/{documentId}` | WebSocket, one document per connection, y-protocols sync and awareness. |
| `GET /healthz`, `GET /metrics` | Liveness and Prometheus metrics. |
| Private listener (`MEMO_MARKDOWN_ADDR`, default `127.0.0.1:4016`) | In-cluster reads and operations: a memo's saved Markdown and current HTML, a whiteboard's PDF, scene and searchable text, whiteboard edits, initial memo state, missing-preview requests. It must bind a private or loopback address on a port other than `PORT` (default 4006) and is not for public routing. |

The service is built from ports and adapters, selected by environment (`cmd/collaboration/internal/config/config.go`):

| Setting | Values | Notes |
|---|---|---|
| `HUB_MODE` | `inmemory`, `redis` | Required, no default. `redis` needs `REDIS_URL`. |
| `CHECKPOINT_STORE` | `inline`, `file-service` | Required, no default. `inline` is in-process and not durable. `file-service` needs `FILE_SERVICE_URL` (File's internal origin) and `PUBLIC_BASE_URL` (read from the environment only). |
| `METADATA_STORE` | `inmemory` (default), `postgres` | `postgres` reads room metadata from the core database and needs `DATABASE_URL`, `DB_TRANSACTION_TIMEOUT` and `NATS_URL`. |
| `AUTH_MODE` | `open` (default), `header` | `header` trusts the gateway-stamped actor id in the header named by `AUTH_TOKEN_HEADER`, which must be set and must not be `Authorization`. |
| `AUTHZ_MODE` | `open`, `authzeval` | Derived from `AUTH_MODE` when unset (`header` gives `authzeval`). `authzeval` needs `AUTH_SERVICE_URL`, Core's internal origin. |

The durable configuration is a single instance: `HUB_MODE=inmemory`, `CHECKPOINT_STORE=file-service`, `METADATA_STORE=postgres`, `AUTH_MODE=header`. Start-up refuses `METADATA_STORE=postgres` with any other checkpoint store or authentication, `CHECKPOINT_STORE=file-service` with `METADATA_STORE=inmemory` (the index would be empty after every restart), and `HUB_MODE=redis` together with `CHECKPOINT_STORE=file-service`, because nothing decides which instance owns a document's saved state.

**Authorization.** The actor comes from the gateway header. For each participant the service asks core for `READ` and `UPDATE_CONTENT` on the document; a reader without `UPDATE_CONTENT` joins as a viewer. When the space lacks the multi-user entitlement for the document type, only one editor is admitted at a time and a second joins read-only. Each instance consumes `access.changed.v1` and disconnects a participant who lost the privilege their mode needs (`cmd/collaboration/internal/domain/service/live_access.go`, #331).

**Persistence.** The whole encoded document is saved as one file in the document's own bucket, created once and then rewritten in place through the file container's internal routes. A save happens `SAVE_DEBOUNCE_MILLIS` (default 2000) after the first unsaved edit, on room release and on shutdown. After `FLUSH_FAILURE_THRESHOLD` (default 5) consecutive failed saves the room is torn down and its unsaved edits are lost. The largest accepted document is `MAX_DOC_BYTES` (default 30 MiB); derived reads (previews, search text, memo Markdown) take the same limit (#100). A room admits `MAX_CONNS_PER_ROOM` connections (default 50). A room with no participants is released after `IDLE_RELEASE_SECONDS` (default 30).

### Server-generated previews

Clients do not upload previews of whiteboards or memos. The collaboration service produces them from saved state (`cmd/collaboration/internal/domain/service/document_preview.go`):

- a whiteboard preview is one 1800 x 720 PNG drawn from the saved scene by the Go renderer in `cmd/collaboration/internal/domain/service/whiteboardrender`, which refuses a scene of more than 10,000 live elements (deleted elements are not counted, #100);
- a memo preview is one Markdown text file.

The first changed, successful save opens a five-second window; at its end the worker renders the latest saved state. The worker draws different documents in parallel, as many at once as the process may use CPUs (`GOMAXPROCS`), and never draws one document twice at once. Releasing the room also renders a final state that has not been published yet. The preview file is created once in the document's bucket and recorded in `document.preview_file_id`; later previews replace its content at the same file id. The create and the replace, and the metadata read of each embedded image, each have their own 30-second deadline, so a File service that accepts one of them and never answers holds one of the preview worker's render goroutines at most that long; the image bytes are read under the File service's own 30-minute bound on making a level (below). The preview keeps its file id except when its settings change. Images embedded in a whiteboard are read only when they are files in the document's own bucket. A failed render or write does not block editing, saving or closing.

Every whiteboard preview render reads the stored preview settings (the `previewSettings` key of `updateDocument`'s `settings`). Auto, the default, draws the full scene. Custom draws the stored coordinates on every preview render. Fixed draws them only when no preview exists, so content saves keep its image. A crop outside the saved export bounds falls back to the full scene. A settings change detaches the preview in the same transaction, and Core then offers a render through the missing-preview request without waiting for it. If that offer is lost, the next save or the recovery sweep draws the preview. Until then the document has no preview.

A recovery sweep runs at start-up and every ten minutes (`startPreviewRecovery` in `cmd/collaboration/internal/app/app.go`). It renders the whiteboards and memos that have saved content and no preview, which also backfills a restored database. Intrinsic failures wait for a new saved revision or preview setting. Temporary failures are eligible again after ten minutes, even across a restart (`document.preview_retry_at`).

A card preview marks an unreadable image and draws the rest. Signing requires a complete rendition and returns a validation refusal when that rendition cannot be drawn. Both paths read each embedded image at the size level it is drawn at (see [Image processing and variants](#image-processing-and-variants)). These reads have no timer shorter than the File service's own: a read waits while the File service writes a missing level, and ends with its caller or after the File service's bound on making a level (`BlobObjectTimeout`, 30 minutes), which the read also takes. A File service that accepts a read and never answers therefore holds one of the preview worker's render goroutines at most that long. A card preview has no shorter deadline. A PDF read is not timed on its way to the collaboration service either (its private listener lifts its write bound for the PDF route), so signing's read ends with Core's 30-second signing call (`TrustCallTimeout`) and a download's with the reader's request, which the File listener's 30-second read cap ends on an HTTP/1.1 connection. No raster image is refused for having more than 16 megapixels. The whiteboard decodes no raster larger than a `screen` copy: an unscaled original that the File service served because it could not write the level's copy is unreadable, so a card preview marks it and signing is refused. An SVG has its own size limits (see [Image processing and variants](#image-processing-and-variants)).

A preview is read like any other file, through `GET /api/files/{file}?owner=<document>&slot=preview`.

## Document signing and the trust gateway

A user can sign a document with a qualified signature from an external provider. The trust gateway (`cmd/file/trust-gateway`) drives the provider; it is mounted inside the file container when any `TRUST_GATEWAY_*` setting is present and the binary is built with the `vips` tag (`cmd/file/trust-gateway/alkemio/mount.go`). Core calls it in-cluster without a key, so a mounted gateway requires `TRUST_GATEWAY_AUTH_DISABLED=true` and no API key; invalid settings stop start-up. Without it the signing routes answer 503.

1. **Request.** `requestSignature(subject)` in core (`internal/app/signing.go`) checks, in order: the document exists and is signable, the caller has `CONTRIBUTE` on it, it is not a template's body, the space holds the signing entitlement, and the caller has a linked signer identity at the provider. A refusal writes nothing.
2. **Attempt.** Core records an `attestation` row with status `pending`, kind `trust.content_signature` and format `pades`, then calls `POST /internal/document/{id}/signature` on the file container.
3. **Preview.** The file container renders the document's PDF by the same per-type path as the PDF download, stores it as a file and starts the provider journey on exactly those bytes, naming the expected signer. A stored `pdf` document is checked first (`cmd/file/signing_pdf.go`, #228): one that cannot be read or is encrypted is a validation refusal, one certified to allow no changes answers `PDF_CERTIFIED_NO_CHANGES`, and one that already carries a signature answers `PDF_COSIGNING_NOT_AVAILABLE`. Core returns the preview file and the provider's consent URL to the browser.
4. **Journey.** The user consents at the provider, which returns to the gateway's callback on the public listener (`GET /oauth/cleverbase/callback`). The journey's state is stored in `attestation.session`, so any instance of the file container can resume it. The provider SDK's session handle is encrypted at rest with the key in `ENCRYPTION_KEY`.
5. **Result.** On completion the gateway stores the signed PDF as a file in the same transaction that records the completed journey, and, when a return URL is configured, redirects the browser to the document's page with `?signingAttemptId=<attestation>`.
6. **Completion.** `completeSignature(attestation)` (`internal/app/signing_complete.go`) is callable by the attempt's issuer with `CONTRIBUTE` on the document. It ends the attempt according to the journey:

| Journey outcome | Attestation status |
|---|---|
| completed | `valid`, with the signed PDF as `payload_file_id` |
| declined | `cancelled` |
| failed | `failed` |
| failed because the authorization or session expired | `expired` |
| deadline passed, whatever the journey reached | `expired` |

A background sweep in core expires pending attempts past their deadline. `verifyAttestation` has the file container re-read a stored PDF, check it against its recorded size and hash, and return the signature integrity result from the provider's SDK (`POST /internal/file/{id}/verification`).

## Configuration reference

A setting comes from its environment variable or from the service's section (`file`, `collaboration`, `core`) of the YAML file named by `ALKEMIO_CONFIG_PATH`; see [Configuration](development.md#configuration). Settings marked *env only* are read from the environment alone.

File container (`internal/config/file.go`, `file_serve.go`, `imaging.go`, `wopi.go`, `trust.go`):

| Setting | Default | Meaning |
|---|---|---|
| `DATABASE_URL`, `DB_TRANSACTION_TIMEOUT` | required | Database. |
| `CORE_INTERNAL_URL` | required | Core's internal origin, for verdicts. |
| `FILE_PORT`, `FILE_INTERNAL_ADDRESS` | `4003`, `:8443` | Listeners. Port 0 lets the kernel pick a free port; each listener's `file server listening` log line reports the port it bound (`listener`, `port`). |
| `FILE_CACHE_DIR`, `FILE_CACHE_BYTES` | required | Local cache and staging directory (absolute); cache size. |
| `FILE_CACHE_RECONCILE_INTERVAL` | `5m` | Cache reconcile and stage reaping; YAML `shared.file_cache.reconcile_interval`. |
| `file.cache.max_residence` (YAML) | `168h` | Longest life of a cache entry. |
| `FILE_REPLICA_INTERVAL` | required | Pause between replication passes. |
| `FILE_STORAGE_CREDENTIALS` | empty | S3 credentials per target; *env only*. |
| `UPLOAD_PUBLIC_KEYS` | required | JSON object of named base64 Ed25519 keys that verify upload tokens; *env only*. |
| `FILE_UPLOAD_STALL_TIMEOUT` | `30s` | Idle limit of an upload body. |
| `IMAGE_PIXEL_BUDGET` | 100,000,000 | Largest decoded image. |
| `VIPS_SCRATCH_DIR`, `VIPS_STREAM_DISC_THRESHOLD`, `VIPS_PIPE_READ_LIMIT` | unset, `0`, `0` | libvips streaming; `0` keeps the libvips default. |
| `WOPI_COLLABORA_URL`, `WOPI_BASE_URL`, `WOPI_TOKEN_SECRET` | unset | Enable and configure WOPI. |
| `WOPI_CALLBACK_URL` | `WOPI_BASE_URL` | Origin Collabora calls back on (`WOPISrc`). |
| `WOPI_FRONTEND_ORIGIN` | unset | `PostMessageOrigin` sent to the editor. |
| `WOPI_PROOF_VALIDATION` | `true` | See [Office documents](#office-documents-wopi). |
| `CONTRIBUTION_WINDOW` | `600s` | Window over which Office edits and views are aggregated into one event per document. |
| `NATS_URL` | unset | Broker of the access changes that revoke Office tokens; required when `WOPI_COLLABORA_URL` is set; *env only*. |
| `COLLAB_INTERNAL_URL` | unset | Collaboration service's private origin, for whiteboard and memo PDFs. |
| `PUBLIC_BASE_URL` | `WOPI_BASE_URL` | Browser origin of managed file links; *env only*. |
| `TRUST_GATEWAY_*` | unset | Enable and configure the signer. |
| `ENCRYPTION_KEY` | required with a signer | Base64 of 32 bytes; seals the provider session handle; *env only*. |

Core (`internal/config/core_upload.go`, `document_open.go`, `bootstrap.go`):

| Setting | Default | Meaning |
|---|---|---|
| `UPLOAD_KEY_ID`, `UPLOAD_PRIVATE_KEY` | required | Key id and base64 Ed25519 private key that sign upload tokens; *env only*. |
| `FILE_INTERNAL_URL` | unset | File's internal origin for WOPI tokens and health; unset, office documents cannot be opened or created blank. |
| `COLLAB_EDIT_URL` | unset | Collaboration's private origin for whiteboard operations, memo initialization and first previews. |
| `COLLAB_PUBLIC_BASE_URL`, `COLLAB_SESSION_TTL`, `COLLAB_SESSION_KEY_ID`, `COLLAB_SESSION_SIGNING_KEY` | unset | Editor URL base, lifetime and Ed25519 key of the whiteboard and memo sessions `openDocument` mints; unset base, those documents cannot be opened. The signing key is *env only*. |
| `FILE_STORAGE_CONFIG` | unset | JSON file of storage targets for the bootstrap; YAML `core.bootstrap.storage_targets`. |

The collaboration service's settings are in [The collaboration service](#the-collaboration-service).
