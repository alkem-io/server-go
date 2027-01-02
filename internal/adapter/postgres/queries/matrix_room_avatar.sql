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

-- name: AddMatrixRoomProfile :exec
-- An unnamed group has no profile until a photo needs one.
INSERT INTO profile(entity_id,entity_type) VALUES(sqlc.arg(room)::uuid,'room') ON CONFLICT (entity_id) DO NOTHING;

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


-- name: SetProfileMatrixAvatarLocator :exec
-- The ordinary slot writer calls this only for an owner projected in Matrix. A sync shows the owner's avatar, so the
-- owner, if a direct or group room, and the direct and group rooms where it holds a role or where its ban names it are
-- marked (#325, #22), in this statement as MarkRoomChanges would.
WITH old_locator AS (
 DELETE FROM link l WHERE l.owner_entity_id=sqlc.arg(owner)::uuid
 AND l.role=public.link_protocol_role('mxc_avatar') AND l.file_id=sqlc.arg(previous)::uuid
 AND l.file_id IS DISTINCT FROM sqlc.narg(file)::uuid
), new_locator AS MATERIALIZED (
 SELECT uuidv7() AS id WHERE sqlc.narg(file)::uuid IS NOT NULL
), marked AS (
 UPDATE room r SET change_tx=pg_current_xact_id() FROM (
  SELECT sqlc.arg(owner)::uuid AS id
  UNION
  SELECT c.resource_id FROM credential c
  WHERE c.actor_id=sqlc.arg(owner)::uuid AND c.resource_type='room' AND c.role::text IN ('member','admin')
  UNION
  SELECT m.scope_id FROM message m
  WHERE m.state_key=sqlc.arg(owner)::uuid::text AND m.owner_actor_id IS NULL AND m.payload->>'membership'='ban'
    AND m.kind_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='member'))
 ) shown
 WHERE r.id=shown.id AND r.kind IN ('direct','group')
)
INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by)
SELECT id,sqlc.arg(owner)::uuid,public.link_protocol_role('mxc_avatar'),'mxc://core/'||id,sqlc.narg(file)::uuid,bound_actor()
FROM new_locator
ON CONFLICT DO NOTHING;
