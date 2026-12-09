-- name: MatrixMessageMediaLimits :one
SELECT (options #>> '{upload_flows,message_media,max_file_size}')::bigint AS max_file_size,
       ARRAY(SELECT jsonb_array_elements_text(options #> '{upload_flows,message_media,allowed_mime}'))::text[] AS allowed_mime
FROM entity_type_config
WHERE entity_type = 'platform';

-- name: ReadMatrixMediaLocator :one
-- Imported links keep their legacy URI; uq_link_mxc_uri makes the verdict lookup unique.
SELECT COALESCE(l.file_id, '00000000-0000-0000-0000-000000000000')::uuid AS file_id,
       verdict.can_read::boolean AS can_read
FROM link l
CROSS JOIN LATERAL public.matrix_media_access(bound_actor(), l.uri) verdict(file_id,can_read)
WHERE l.id = sqlc.arg(locator)::uuid AND l.file_id = verdict.file_id
  AND l.role IN (public.link_protocol_role('mxc'), public.link_protocol_role('mxc_avatar'));

-- name: StageMatrixMediaLocator :exec
INSERT INTO link(id, owner_entity_id, role, uri, file_id, created_by)
SELECT f.id, f.created_by, public.link_protocol_role('mxc'), sqlc.arg(uri)::text, f.id, f.created_by
FROM file f
WHERE f.id = sqlc.arg(file)::uuid
  AND f.bucket_id = sqlc.arg(bucket)::uuid AND f.created_by = bound_actor()
  AND f.attachment_state <> 'deleted'
ON CONFLICT (id) DO NOTHING;

-- name: MatrixMediaUploadComplete :one
SELECT EXISTS (
 SELECT FROM file f JOIN link l ON l.id = f.id
 WHERE f.id = sqlc.arg(file)::uuid
   AND f.bucket_id = sqlc.arg(bucket)::uuid AND f.created_by = bound_actor()
   AND f.attachment_state <> 'deleted'
   AND l.created_by = f.created_by AND l.uri = sqlc.arg(uri)::text
   AND l.role = public.link_protocol_role('mxc')
)::boolean AS complete;

-- name: MatrixMediaForSend :one
SELECT f.id, f.mime, f.size, f.content_metadata, (source_room.id IS NOT NULL)::boolean AS associated,
  (SELECT target.kind FROM room target WHERE target.id = sqlc.arg(room)::uuid)::text AS room_kind
FROM link l
CROSS JOIN LATERAL (
  SELECT id,mime,size,content_metadata,created_by,attachment_state FROM file
  WHERE id=l.file_id AND attachment_state<>'deleted' OFFSET 0
) f
LEFT JOIN LATERAL (SELECT id FROM room WHERE id=l.owner_entity_id OFFSET 0) source_room ON true
WHERE l.role = public.link_protocol_role('mxc') AND l.id = sqlc.arg(locator)::uuid
  AND CASE
    WHEN source_room.id = sqlc.arg(room)::uuid THEN EXISTS (
      SELECT FROM message m
      WHERE m.media_locator_id = sqlc.arg(locator)::uuid AND m.scope_id = sqlc.arg(room)::uuid
        AND m.media_file_id = f.id
    )
    WHEN source_room.id IS NOT NULL THEN EXISTS (
      SELECT FROM public.matrix_media_access(bound_actor(), l.uri) verdict WHERE verdict.file_id = f.id AND verdict.can_read
    )
    ELSE l.owner_entity_id = bound_actor() AND l.created_by = bound_actor()
       AND f.created_by = bound_actor() AND f.attachment_state = 'never'
  END;

-- name: AssociateMatrixMedia :execrows
UPDATE link
SET owner_entity_id = sqlc.arg(room)::uuid, file_id = sqlc.arg(owned_file)::uuid
WHERE id = sqlc.arg(locator)::uuid AND role = public.link_protocol_role('mxc')
  AND file_id = sqlc.arg(source_file)::uuid AND owner_entity_id = bound_actor() AND created_by = bound_actor();

-- name: InsertMatrixMediaOccurrence :exec
INSERT INTO link(id, owner_entity_id, role, uri, file_id, created_by)
VALUES(sqlc.arg(file)::uuid, sqlc.arg(room)::uuid, public.link_protocol_role('mxc'), sqlc.arg(uri)::text, sqlc.arg(file)::uuid, bound_actor());

-- name: ClearRedactedMatrixMedia :many
UPDATE message m SET media_file_id = NULL, media_locator_id = NULL
FROM (
 SELECT old.id, old.media_file_id, old.media_locator_id
 FROM message_redaction_targets(sqlc.arg(target)::uuid) targets
 JOIN message old ON old.id = targets.id AND old.scope_id = sqlc.arg(room)::uuid
 WHERE old.media_locator_id IS NOT NULL
) removed
WHERE m.id = removed.id AND m.media_locator_id = removed.media_locator_id
RETURNING removed.media_file_id::uuid AS file_id, removed.media_locator_id::uuid AS locator_id;

-- name: RetireUnusedMatrixMedia :exec
DELETE FROM link l
WHERE l.id = ANY(sqlc.arg(locators)::uuid[]) AND l.owner_entity_id = sqlc.arg(room)::uuid
  AND l.role = public.link_protocol_role('mxc')
  AND l.id NOT IN (
    SELECT DISTINCT m.media_locator_id
    FROM message m
    WHERE m.media_locator_id = ANY(sqlc.arg(locators)::uuid[])
    -- Read in locator-index order; the distinct set cannot exceed the number of input keys.
    ORDER BY m.media_locator_id
    LIMIT cardinality(sqlc.arg(locators)::uuid[])
  );
