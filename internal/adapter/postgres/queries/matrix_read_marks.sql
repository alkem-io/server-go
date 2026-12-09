-- name: MatrixReadMarkerKinds :many
SELECT id, name, options
FROM attribute_type
WHERE namespace = 'native' AND kind = 'message' AND options->>'retry' = 'monotone';

-- name: WriteMatrixReadMarker :one
WITH readable AS MATERIALIZED (
 SELECT r.id
 FROM room r CROSS JOIN LATERAL public.authz_evaluate(
  ARRAY[ROW(r.id,'READ'::public.authz_privilege)::public.authz_demand],false) verdict
 WHERE r.id = sqlc.arg(room)::uuid AND verdict.allowed
), target AS MATERIALIZED (
 SELECT m.id, m.origin_server_ts
 FROM readable r JOIN message m ON m.scope_id = r.id
 JOIN attribute_type t ON t.id = m.kind_id
 WHERE m.id = sqlc.arg(event)::uuid AND m.owner_actor_id IS NULL
  AND t.namespace = 'native' AND t.options->>'channel' = 'timeline'
  AND CASE
   WHEN sqlc.arg(relation)::text = 'fully_read' OR sqlc.arg(payload)::jsonb->>'category' = 'unthreaded' THEN true
   WHEN sqlc.arg(payload)::jsonb->>'category' = 'main' THEN m.reply_root_id IS NULL
   ELSE (m.id = sqlc.narg(root)::uuid OR m.reply_root_id = sqlc.narg(root)::uuid)
    AND EXISTS (
     SELECT FROM message root JOIN attribute_type rt ON rt.id = root.kind_id
     WHERE root.id = sqlc.narg(root)::uuid AND root.scope_id = r.id
      AND root.owner_actor_id IS NULL AND root.reply_root_id IS NULL
      AND COALESCE(root.relation_kind,'reply') = 'reply'
      AND rt.namespace = 'native' AND rt.name IN ('text','media')
    )
  END
), previous AS MATERIALIZED (
 SELECT current.id
 FROM target
 CROSS JOIN LATERAL (
  SELECT mark.id
  FROM message mark JOIN message anchor ON anchor.scope_id = mark.scope_id AND anchor.id = mark.relation_id
  WHERE mark.scope_id = sqlc.arg(room)::uuid AND mark.kind_id = sqlc.arg(kind)::uuid AND mark.state_key = sqlc.arg(state_key)::text
   AND mark.owner_actor_id IS NOT DISTINCT FROM sqlc.narg(owner)::uuid
   AND anchor.origin_server_ts >= target.origin_server_ts
  ORDER BY anchor.origin_server_ts DESC LIMIT 1
 ) current
), inserted AS (
 INSERT INTO message(id,scope_id,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,reply_root_id,
                     payload,dedupe_key,request_hash,origin_server_ts)
 SELECT sqlc.arg(id)::uuid, sqlc.arg(room)::uuid, sqlc.arg(kind)::uuid, bound_actor(), sqlc.narg(owner)::uuid,
        sqlc.arg(state_key)::text, target.id, sqlc.arg(relation)::text, sqlc.narg(root)::uuid, sqlc.arg(payload)::jsonb,
        sqlc.arg(dedupe)::bytea, sqlc.arg(dedupe)::bytea,
        greatest(floor(extract(epoch FROM now())*1000)::bigint,
                 (SELECT max(m.origin_server_ts)+1 FROM message m WHERE m.scope_id=sqlc.arg(room)::uuid))
 FROM target
 WHERE NOT EXISTS(SELECT FROM previous)
 ON CONFLICT(dedupe_key) DO NOTHING
 RETURNING id
)
SELECT EXISTS(SELECT FROM readable)::boolean AS allowed, EXISTS(SELECT FROM target)::boolean AS valid,
       EXISTS(SELECT FROM inserted)::boolean AS inserted,
       COALESCE((SELECT id FROM inserted),(SELECT id FROM previous),'00000000-0000-0000-0000-000000000000')::uuid AS id;

-- name: MatrixReadMarkerDuplicate :one
SELECT id FROM message WHERE dedupe_key = sqlc.arg(dedupe)::bytea;

-- name: ReadMatrixRoomMarkers :many
WITH selected AS MATERIALIZED (
 SELECT id FROM room WHERE id = ANY(sqlc.arg(rooms)::uuid[])
), readable AS MATERIALIZED (
 SELECT id AS room_id FROM selected WHERE sqlc.arg(read_checked)::boolean
 UNION ALL
 SELECT verdict.target FROM (
  SELECT ARRAY(SELECT ROW(id,'READ'::public.authz_privilege)::public.authz_demand FROM selected) AS requests
  WHERE NOT sqlc.arg(read_checked)::boolean
 ) demands
 CROSS JOIN LATERAL public.authz_evaluate(demands.requests,false) verdict(target,privilege,allowed,proofs)
 WHERE verdict.allowed
), current AS (
 SELECT DISTINCT ON (m.scope_id, m.kind_id, m.owner_actor_id, m.state_key)
        m.id, m.scope_id, m.kind_id, m.tx, t.name AS kind, (t.options->>'channel')::text AS channel,
        (t.options->>'state')::text AS state, m.sender_id, m.owner_actor_id, m.state_key,
        m.relation_id, m.payload, m.created_at
 FROM readable r JOIN message m ON m.scope_id = r.room_id
 JOIN attribute_type t ON t.id = m.kind_id
 JOIN message target ON target.scope_id = m.scope_id AND target.id = m.relation_id
 WHERE t.namespace = 'native' AND m.state_key IS NOT NULL
  AND (t.name = 'fully_read' AND m.owner_actor_id = bound_actor()
       OR NOT sqlc.arg(fully_read_only)::boolean
        AND (t.name = 'receipt' AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
             OR t.name = 'private_receipt' AND m.owner_actor_id = bound_actor()))
 ORDER BY m.scope_id, m.kind_id, m.owner_actor_id, m.state_key, target.origin_server_ts DESC, m.origin_server_ts DESC
)
SELECT current.id, scope_id, kind, channel, state, sender_id, owner_actor_id, state_key, relation_id, payload, created_at
FROM current
WHERE sqlc.narg(since_snapshot)::text IS NULL OR scope_id=ANY(sqlc.narg(fresh_rooms)::uuid[])
   OR NOT pg_visible_in_snapshot(tx, sqlc.narg(since_snapshot)::text::pg_snapshot)
ORDER BY scope_id,kind_id,owner_actor_id,state_key;
