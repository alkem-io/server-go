-- name: MatrixReadMarkerKinds :many
SELECT id, name, options
FROM attribute_type
WHERE namespace = 'native' AND kind = 'message' AND options->>'retry' = 'monotone';

-- name: WriteMatrixReadMarker :one
-- A marker key (room, kind, owner, state key) has one row, which only moves forward. A write on a newer target updates
-- it in place, and sets tx again so a sync token sees the move (S21). A write on the same or an older target leaves it.
-- The key's unique index turns a concurrent first write into that update.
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
), written AS (
 INSERT INTO message AS mark(id,scope_id,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,
                             reply_root_id,payload,dedupe_key,request_hash,origin_server_ts)
 SELECT sqlc.arg(id)::uuid, sqlc.arg(room)::uuid, sqlc.arg(kind)::uuid, bound_actor(), sqlc.narg(owner)::uuid,
        sqlc.arg(state_key)::text, target.id, sqlc.arg(relation)::text, sqlc.narg(root)::uuid, sqlc.arg(payload)::jsonb,
        sqlc.arg(dedupe)::bytea, sqlc.arg(dedupe)::bytea,
        greatest(floor(extract(epoch FROM now())*1000)::bigint,
                 (SELECT max(m.origin_server_ts)+1 FROM message m WHERE m.scope_id=sqlc.arg(room)::uuid))
 FROM target
 ON CONFLICT (scope_id,kind_id,owner_actor_id,state_key) WHERE relation_kind IN ('receipt','fully_read') DO UPDATE
 SET relation_id = excluded.relation_id, origin_server_ts = excluded.origin_server_ts, payload = excluded.payload,
     dedupe_key = excluded.dedupe_key, request_hash = excluded.request_hash, created_at = excluded.created_at,
     tx = pg_current_xact_id()
 WHERE NOT EXISTS (SELECT FROM message current
                   WHERE current.id = mark.relation_id AND current.origin_server_ts >= (SELECT origin_server_ts FROM target))
 RETURNING mark.id
)
SELECT EXISTS(SELECT FROM readable)::boolean AS allowed, EXISTS(SELECT FROM target)::boolean AS valid,
       EXISTS(SELECT FROM written)::boolean AS written,
       COALESCE((SELECT id FROM written),
                (SELECT cur.id FROM message cur
                 WHERE cur.scope_id = sqlc.arg(room)::uuid AND cur.kind_id = sqlc.arg(kind)::uuid
                  AND cur.state_key = sqlc.arg(state_key)::text AND cur.owner_actor_id IS NOT DISTINCT FROM sqlc.narg(owner)::uuid
                  AND cur.relation_kind IN ('receipt','fully_read')),
                '00000000-0000-0000-0000-000000000000')::uuid AS id;

-- name: MatrixReadMarkerCurrent :one
-- The key's row, inserted by a concurrent write the writer's snapshot did not show.
SELECT id FROM message
WHERE scope_id = sqlc.arg(room)::uuid AND kind_id = sqlc.arg(kind)::uuid AND state_key = sqlc.arg(state_key)::text
  AND owner_actor_id IS NOT DISTINCT FROM sqlc.narg(owner)::uuid AND relation_kind IN ('receipt','fully_read');

-- name: ReadMatrixRoomMarkers :many
-- Each readable room's current markers: a marker key (room, kind, owner, state key) has one row. The marker kinds are
-- read once, by attribute_type's key, into one row that drives the probes, so they never run once per kind. One probe
-- per room through the state indexes: the fence keeps the planner from walking message rows and probing the rooms per
-- row. The owner condition is the kind filter's, weakened to message.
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
), kinds AS MATERIALIZED (
 SELECT array_agg(t.id) AS ids, array_agg(t.name) AS names, array_agg(t.options->>'channel') AS channels,
        array_agg(t.options->>'state') AS states
 FROM attribute_type t WHERE t.namespace = 'native' AND t.name IN ('fully_read', 'receipt', 'private_receipt')
)
SELECT m.id, m.scope_id, k.names[m.at]::text AS kind, k.channels[m.at]::text AS channel, k.states[m.at]::text AS state,
       m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload, m.created_at
FROM kinds k CROSS JOIN LATERAL (
 SELECT m.*, array_position(k.ids, m.kind_id) AS at FROM readable r
 CROSS JOIN LATERAL (
  SELECT m.id, m.scope_id, m.kind_id, m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload,
         m.created_at
  FROM message m
  WHERE m.scope_id = r.room_id AND m.kind_id = ANY(k.ids) AND m.state_key IS NOT NULL
   AND (m.owner_actor_id = bound_actor()
        OR NOT sqlc.arg(fully_read_only)::boolean AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL)
  OFFSET 0
 ) m
 OFFSET 0
) m
WHERE (k.names[m.at] = 'fully_read' AND m.owner_actor_id = bound_actor()
       OR NOT sqlc.arg(fully_read_only)::boolean
        AND (k.names[m.at] = 'receipt' AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
             OR k.names[m.at] = 'private_receipt' AND m.owner_actor_id = bound_actor()))
ORDER BY m.scope_id, m.kind_id, m.owner_actor_id, m.state_key;

-- name: ReadMatrixRoomMarkersSince :many
-- Each readable room's markers moved after the position: a key's one row is written again on every move, so the rows
-- the position does not show are exactly the moved markers. One (scope_id, tx) probe per room; the marker kinds are
-- read once into one row that drives the probes. The caller reads a room fresh to the client in full.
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
), kinds AS MATERIALIZED (
 SELECT array_agg(t.id) AS ids, array_agg(t.name) AS names, array_agg(t.options->>'channel') AS channels,
        array_agg(t.options->>'state') AS states
 FROM attribute_type t WHERE t.namespace = 'native' AND t.name IN ('fully_read', 'receipt', 'private_receipt')
)
SELECT m.id, m.scope_id, k.names[m.at]::text AS kind, k.channels[m.at]::text AS channel, k.states[m.at]::text AS state,
       m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload, m.created_at
FROM kinds k CROSS JOIN LATERAL (
 SELECT m.*, array_position(k.ids, m.kind_id) AS at FROM readable r
 CROSS JOIN LATERAL (
  SELECT m.id, m.scope_id, m.kind_id, m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload,
         m.created_at
  FROM message m
  WHERE m.scope_id = r.room_id AND m.tx >= pg_snapshot_xmin(sqlc.arg(since_snapshot)::text::pg_snapshot)
   AND NOT pg_visible_in_snapshot(m.tx, sqlc.arg(since_snapshot)::text::pg_snapshot) AND m.state_key IS NOT NULL
  OFFSET 0
 ) m
 OFFSET 0
) m
WHERE (k.names[m.at] = 'fully_read' AND m.owner_actor_id = bound_actor()
       OR NOT sqlc.arg(fully_read_only)::boolean
        AND (k.names[m.at] = 'receipt' AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
             OR k.names[m.at] = 'private_receipt' AND m.owner_actor_id = bound_actor()))
ORDER BY m.scope_id, m.kind_id, m.owner_actor_id, m.state_key;
