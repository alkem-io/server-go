-- name: NeverAttachedFiles :many
-- The 24-hour removal's candidates: committed uploads never attached and older than
-- the platform's staging grace, keyset-paged by id.
SELECT f.id,f.content_hash,f.bucket_id FROM file f
WHERE f.attachment_state='never' AND f.created_at < (
 SELECT now()-make_interval(secs=>c.file_staging_grace_seconds) FROM entity_type_config c WHERE c.entity_type='platform')
 AND (sqlc.narg(after_id)::uuid IS NULL OR f.id>sqlc.narg(after_id)::uuid)
ORDER BY f.id LIMIT 1000;

-- name: RemoveNeverAttachedFile :one
-- Recheck the row's age and attachment history when deleting it. Its blob stays.
WITH removed AS (
 DELETE FROM file f USING entity_type_config c
 WHERE f.id=sqlc.arg(id) AND c.entity_type='platform' AND f.attachment_state='never'
  AND f.created_at < now()-make_interval(secs=>c.file_staging_grace_seconds)
 RETURNING 1
)
SELECT EXISTS(SELECT 1 FROM removed)::boolean AS removed;
