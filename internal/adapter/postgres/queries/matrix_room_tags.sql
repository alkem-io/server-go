-- name: MatrixRoomTagReadable :one
-- Tags can name physical rooms or projected navigation nodes, but only while
-- the viewer may READ that node.
WITH target AS MATERIALIZED (
 SELECT e.id FROM entity e
 CROSS JOIN LATERAL (SELECT options FROM entity_type_config WHERE entity_type=e.entity_type OFFSET 0) cfg
 WHERE e.id=sqlc.arg(room)::uuid
   AND (cfg.options#>'{messaging,matrix_space}'='true'::jsonb OR EXISTS (
    SELECT FROM room r WHERE r.id=sqlc.arg(room)::uuid
   ))
)
SELECT EXISTS (
 SELECT FROM target
 CROSS JOIN LATERAL public.authz_evaluate(ARRAY[ROW(target.id,'READ')::public.authz_demand],false) verdict
 WHERE verdict.allowed
)::boolean AS allowed;

-- name: ReadNativeRoomAccountData :many
-- The caller supplies rooms admitted in the same read snapshot.
SELECT r.id::uuid AS room_id, tags.value
FROM unnest(sqlc.arg(rooms)::uuid[]) r(id)
JOIN entity_actor_attribute tags ON tags.entity_id=bound_actor() AND tags.actor_id=bound_actor()
  AND tags.attribute_type_id=sqlc.arg(kind)::uuid AND tags.state_key=r.id::text;

-- name: UpdateMatrixActorState :execrows
UPDATE entity_actor_attribute
SET value=sqlc.arg(value)::jsonb,updated_at=now()
WHERE entity_id=bound_actor() AND actor_id=bound_actor() AND attribute_type_id=sqlc.arg(kind)::uuid
  AND state_key=sqlc.arg(key)::uuid::text AND value=sqlc.arg(previous)::jsonb;

-- name: MatrixActorStateForPairs :many
-- Each actor's native state of that name under the paired key: a room's tags, or the actor's own push settings. Each
-- distinct pair is read once by its key.
SELECT pair.actor_id::uuid AS actor_id, pair.room_id::uuid AS room_id, tags.value
FROM attribute_type kind
CROSS JOIN (
  SELECT DISTINCT p.actor_id, p.room_id FROM ROWS FROM (unnest(sqlc.arg(actors)::uuid[]), unnest(sqlc.arg(rooms)::uuid[])) p(actor_id, room_id)
) pair
CROSS JOIN LATERAL (
  SELECT a.value FROM entity_actor_attribute a WHERE a.entity_id=pair.actor_id AND a.actor_id=pair.actor_id
    AND a.attribute_type_id=kind.id AND a.state_key=pair.room_id::text OFFSET 0
) tags
WHERE kind.namespace='native' AND kind.kind='actor_state' AND kind.name=sqlc.arg(name)::text;

-- name: RemoveMatrixMemberRoomTag :exec
UPDATE entity_actor_attribute tags
SET value=tags.value #- ARRAY['tags',sqlc.arg(tag)::text],updated_at=now()
FROM attribute_type kind
WHERE kind.namespace='native' AND kind.kind='actor_state' AND kind.name='room_tags'
  AND tags.attribute_type_id=kind.id AND tags.entity_id=sqlc.arg(member)::uuid
  AND tags.actor_id=sqlc.arg(member)::uuid AND tags.state_key=sqlc.arg(room)::uuid::text
  AND tags.value->'tags' ? sqlc.arg(tag)::text;
