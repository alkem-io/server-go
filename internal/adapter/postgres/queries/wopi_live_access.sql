-- name: SnapshotWOPIAccessTokens :many
SELECT t.id,t.actor_id,t.permissions,coalesce(owner.document_id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS document_id
FROM access_tokens t
LEFT JOIN LATERAL (
 SELECT (array_agg(d.id))[1]::uuid AS document_id
 FROM (SELECT id FROM document WHERE content_file_id=t.file_id LIMIT 2) d
 HAVING count(*)=1
) owner ON true
WHERE t.expires_at>now() AND (sqlc.narg(actor)::uuid IS NULL OR t.actor_id=sqlc.narg(actor)::uuid);

-- name: DeleteWOPIAccessTokens :exec
DELETE FROM access_tokens WHERE id=ANY(sqlc.arg(ids)::uuid[]);
