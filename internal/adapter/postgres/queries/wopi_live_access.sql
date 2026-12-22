-- name: SnapshotWOPIAccessTokens :many
WITH tokens AS MATERIALIZED (
 SELECT id,actor_id,permissions,file_id FROM access_tokens WHERE expires_at>sqlc.arg(now)::timestamptz
), owners AS (
 SELECT content_file_id,(array_agg(id))[1]::uuid AS document_id
 FROM document WHERE content_file_id=ANY(ARRAY(SELECT file_id FROM tokens))
 GROUP BY content_file_id HAVING count(*)=1
)
SELECT t.id,t.actor_id,t.permissions,o.document_id
FROM tokens t LEFT JOIN owners o ON o.content_file_id=t.file_id;

-- name: DeleteWOPIAccessTokens :exec
DELETE FROM access_tokens WHERE id=ANY(sqlc.arg(ids)::uuid[]);
