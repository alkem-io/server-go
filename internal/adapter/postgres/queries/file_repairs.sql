-- name: FileRepairCandidates :many
SELECT f.id,f.name,f.mime,f.content_hash,b.name AS blob_name,b.size
FROM file f JOIN blob b ON b.content_hash=f.content_hash AND b.committed
WHERE f.id>sqlc.arg(cursor)::uuid AND
 CASE WHEN sqlc.arg(dimensions)::boolean THEN f.mime LIKE 'image/%'
  AND NOT (f.content_metadata ?| ARRAY['imageWidth','imageHeight','_decodeFailed'])
 ELSE f.mime=ANY(sqlc.arg(generic_mime)::text[]) END
ORDER BY f.id LIMIT 500;

-- name: RepairFileMIME :execrows
UPDATE file SET mime=sqlc.arg(next_mime)::text,content_metadata=content_metadata||sqlc.arg(metadata)::jsonb
WHERE id=sqlc.arg(id)::uuid AND content_hash=sqlc.arg(hash)::bytea
 AND mime=sqlc.arg(previous_mime)::text AND name=sqlc.arg(original_name)::text;
