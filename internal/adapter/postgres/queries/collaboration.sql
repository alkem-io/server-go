-- name: CollaborationDocument :one
SELECT d.doc_type::text AS doc_type,d.content_version,d.content_file_id,d.preview_file_id,
 entity_bucket(d.id)::uuid AS bucket, e.created_at,d.updated_at,
 EXISTS(SELECT FROM space_entitlements(entity_space(d.id)) se
  WHERE se.entitlement=cfg.options#>>ARRAY['document_types',d.doc_type::text,'multi_user_entitlement'])::boolean AS multi_user,
 (SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=d.id AND t.namespace='core' AND t.name='preview_settings')::jsonb AS preview_settings
FROM document d JOIN entity e ON e.id=d.id CROSS JOIN entity_type_config cfg
WHERE d.id=sqlc.arg(id)::uuid AND public.document_engine(d.doc_type)='yjs' AND cfg.entity_type='document';

-- name: SaveCollaborationDocument :one
WITH saved AS (
 UPDATE document SET content_version=sqlc.arg(version)::bigint,preview_retry_at=NULL,updated_at=now()
 WHERE id=sqlc.arg(id)::uuid AND content_file_id IS NOT NULL RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM saved) RETURNING parent_id;

-- name: SetCollaborationPreview :execrows
WITH saved AS (
 UPDATE document d SET preview_file_id=sqlc.arg(file)::uuid,preview_retry_at=NULL,updated_at=now()
 WHERE d.id=sqlc.arg(id)::uuid AND d.preview_file_id IS NULL AND d.content_file_id=sqlc.arg(source)::uuid
  AND d.content_version=sqlc.arg(version)::bigint
  AND EXISTS(SELECT FROM file f WHERE f.id=d.content_file_id AND f.content_hash=sqlc.arg(source_hash)::bytea)
 RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM saved);

-- name: CollaborationReferencedFiles :many
SELECT id AS file_id FROM file WHERE owner_entity_id=sqlc.arg(id)::uuid;

-- name: MissingCollaborationPreviews :many
SELECT id FROM document
WHERE doc_type IN ('excalidraw','richtext') AND content_file_id IS NOT NULL AND preview_file_id IS NULL
 AND (preview_retry_at IS NULL OR preview_retry_at <= now())
ORDER BY id;

-- name: DeferCollaborationPreview :exec
UPDATE document SET preview_retry_at=COALESCE(sqlc.narg(retry_at)::timestamptz, 'infinity'::timestamptz),updated_at=now()
WHERE id=sqlc.arg(id)::uuid AND preview_file_id IS NULL
 AND content_version=sqlc.arg(version)::bigint AND updated_at=sqlc.arg(observed_at)::timestamptz;

-- name: CollaborativeFileOwner :one
SELECT d.id FROM document d WHERE d.content_file_id=sqlc.arg(file)::uuid AND public.document_engine(d.doc_type)='yjs';
