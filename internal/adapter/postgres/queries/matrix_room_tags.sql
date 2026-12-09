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

-- name: ReadNativeRoomTags :many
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
