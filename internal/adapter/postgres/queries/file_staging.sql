-- name: NeverAttachedFiles :many
-- The 24-hour removal's candidates: committed uploads never attached and older than
-- the platform's staging grace, keyset-paged by id.
SELECT f.id,f.content_hash,f.bucket_id FROM file f
WHERE f.attachment_state='never' AND f.created_at < (
 SELECT now()-make_interval(secs=>c.file_staging_grace_seconds) FROM entity_type_config c WHERE c.entity_type='platform')
 AND (sqlc.narg(after_id)::uuid IS NULL OR f.id>sqlc.narg(after_id)::uuid)
ORDER BY f.id LIMIT 1000;

-- name: RemoveNeverAttachedFile :one
-- Recheck the row's age and attachment history when deleting it. Its blob stays. An unsent Matrix
-- upload's staged locator (link id = file id) still names it and goes with it; a sent one names the room's copy.
WITH removed AS (
 DELETE FROM file f USING entity_type_config c
 WHERE f.id=sqlc.arg(id) AND c.entity_type='platform' AND f.attachment_state='never'
  AND f.created_at < now()-make_interval(secs=>c.file_staging_grace_seconds)
 RETURNING f.id
), staged AS (
 DELETE FROM link l USING removed r WHERE l.id=r.id AND l.file_id=r.id
)
SELECT EXISTS(SELECT 1 FROM removed)::boolean AS removed;

-- name: RemoveAbortedBlobs :exec
-- An upload is admitted within the staging grace of its stage, which starts before its last prepare, and its admission
-- restarts the blob's age until its transaction ends. Twice the grace after the last prepare or admission, an
-- uncommitted blob that no file names is an aborted upload: its row and replica rows go, its bytes stay (#414).
DELETE FROM blob b USING entity_type_config c
WHERE c.entity_type='platform' AND NOT b.committed
 AND b.created_at < now()-make_interval(secs=>2*c.file_staging_grace_seconds)
 AND NOT EXISTS (SELECT FROM file f WHERE f.content_hash=b.content_hash);
