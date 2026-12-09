-- name: FindStagedMatrixRoomAvatar :one
SELECT f.id, f.mime FROM link l JOIN file f ON f.id=l.file_id
WHERE l.id=sqlc.arg(locator)::uuid AND l.role=public.link_protocol_role('mxc')
  AND l.created_by=bound_actor() AND l.owner_entity_id=bound_actor()
  AND f.created_by=bound_actor() AND f.id=l.id AND f.attachment_state='never';

-- name: AdoptMatrixRoomAvatar :execrows
UPDATE link l
SET owner_entity_id=sqlc.arg(room)::uuid, role=public.link_protocol_role('mxc_avatar'),
    uri='mxc://core/'||l.id, file_id=sqlc.arg(avatar_file)::uuid
WHERE l.id=sqlc.arg(locator)::uuid AND l.role=public.link_protocol_role('mxc')
  AND l.created_by=bound_actor() AND l.owner_entity_id=bound_actor() AND l.file_id=sqlc.arg(source_file)::uuid
  AND EXISTS (SELECT FROM profile p WHERE p.entity_id=sqlc.arg(room)::uuid AND p.avatar_file_id=sqlc.arg(avatar_file)::uuid);

-- name: CurrentMatrixRoomAvatar :one
SELECT p.avatar_file_id AS file, COALESCE(l.id, '00000000-0000-0000-0000-000000000000')::uuid AS locator
FROM profile p LEFT JOIN link l ON l.owner_entity_id=p.entity_id AND l.file_id=p.avatar_file_id
  AND l.role=public.link_protocol_role('mxc_avatar')
WHERE p.entity_id=sqlc.arg(room)::uuid;

-- name: RetireSupersededMatrixRoomAvatars :many
DELETE FROM link l USING profile p
WHERE p.entity_id=sqlc.arg(room)::uuid AND l.owner_entity_id=p.entity_id
  AND l.role=public.link_protocol_role('mxc_avatar') AND l.file_id IS DISTINCT FROM p.avatar_file_id
RETURNING l.file_id::uuid AS file;
