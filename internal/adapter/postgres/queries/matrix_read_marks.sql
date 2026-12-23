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
-- Each readable room's current markers: per key (room, kind, owner, state key) the one on its newest target, since
-- concurrent writes can leave a newer row on an older target. The marker kinds are read once, by attribute_type's key,
-- and joined to the rows by id. One probe per room through the state indexes, then one per marker for its target: the
-- fences keep the planner from walking message rows and probing the rooms per row. The owner condition is the kind
-- filter's, weakened to message.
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
 SELECT t.id, t.name, (t.options->>'channel')::text AS channel, (t.options->>'state')::text AS state
 FROM attribute_type t WHERE t.namespace = 'native' AND t.name IN ('fully_read', 'receipt', 'private_receipt')
)
SELECT DISTINCT ON (m.scope_id, m.kind_id, m.owner_actor_id, m.state_key)
       m.id, m.scope_id, t.name AS kind, t.channel, t.state,
       m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload, m.created_at
FROM (
 SELECT m.* FROM readable r
 CROSS JOIN LATERAL (
  SELECT m.id, m.scope_id, m.kind_id, m.sender_id, m.owner_actor_id, m.state_key, m.relation_id, m.payload,
         m.created_at, m.origin_server_ts
  FROM message m
  WHERE m.scope_id = r.room_id AND m.kind_id = ANY(ARRAY(SELECT id FROM kinds)) AND m.state_key IS NOT NULL
   AND (m.owner_actor_id = bound_actor()
        OR NOT sqlc.arg(fully_read_only)::boolean AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL)
  OFFSET 0
 ) m
 OFFSET 0
) m
JOIN kinds t ON t.id = m.kind_id
CROSS JOIN LATERAL (
 SELECT target.origin_server_ts FROM message target WHERE target.scope_id = m.scope_id AND target.id = m.relation_id
 OFFSET 0
) target
WHERE (t.name = 'fully_read' AND m.owner_actor_id = bound_actor()
       OR NOT sqlc.arg(fully_read_only)::boolean
        AND (t.name = 'receipt' AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
             OR t.name = 'private_receipt' AND m.owner_actor_id = bound_actor()))
ORDER BY m.scope_id, m.kind_id, m.owner_actor_id, m.state_key, target.origin_server_ts DESC, m.origin_server_ts DESC;

-- name: ReadMatrixRoomMarkersSince :many
-- Each readable room's markers changed after the position. Only a key with a row the position does not show can have
-- a new current marker; those keys come from one (scope_id, tx) probe per room. A marker always points at its target
-- and is never older than it: WriteMatrixReadMarker, the only writer, stamps greatest(now, room max + 1). So a row
-- stamped before the target of the key's newest row points at an older target and cannot be current: only the key's
-- rows from that target's time on are compared, newest target first. One branch runs per key, a top-1 read through
-- its state index: public receipts, or the reader's own markers. The current marker is new when the position does not
-- show it. The marker kinds are read once and joined to the changed rows by id. The caller reads a room fresh to the
-- client in full.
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
 SELECT t.id, t.name, (t.options->>'channel')::text AS channel, (t.options->>'state')::text AS state
 FROM attribute_type t WHERE t.namespace = 'native' AND t.name IN ('fully_read', 'receipt', 'private_receipt')
), changed AS MATERIALIZED (
 SELECT DISTINCT m.scope_id, m.kind_id, m.owner_actor_id, m.state_key, t.name AS kind, t.channel, t.state
 FROM (
  SELECT m.* FROM readable r
  CROSS JOIN LATERAL (
   SELECT m.scope_id, m.kind_id, m.owner_actor_id, m.state_key, m.sender_id FROM message m
   WHERE m.scope_id = r.room_id AND m.tx >= pg_snapshot_xmin(sqlc.arg(since_snapshot)::text::pg_snapshot)
    AND NOT pg_visible_in_snapshot(m.tx, sqlc.arg(since_snapshot)::text::pg_snapshot) AND m.state_key IS NOT NULL
   OFFSET 0
  ) m
  OFFSET 0
 ) m
 JOIN kinds t ON t.id = m.kind_id
 WHERE (t.name = 'fully_read' AND m.owner_actor_id = bound_actor()
       OR NOT sqlc.arg(fully_read_only)::boolean
        AND (t.name = 'receipt' AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
             OR t.name = 'private_receipt' AND m.owner_actor_id = bound_actor()))
)
SELECT c.id, k.scope_id, k.kind, k.channel, k.state, c.sender_id, k.owner_actor_id, k.state_key, c.relation_id,
       c.payload, c.created_at
FROM changed k
CROSS JOIN LATERAL (
 SELECT target.origin_server_ts AS since_ts
 FROM (
  (SELECT m.relation_id FROM message m
   WHERE k.owner_actor_id IS NULL AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
    AND m.scope_id = k.scope_id AND m.kind_id = k.kind_id AND m.state_key = k.state_key
   ORDER BY m.origin_server_ts DESC LIMIT 1)
  UNION ALL
  (SELECT m.relation_id FROM message m
   WHERE k.owner_actor_id IS NOT NULL AND m.owner_actor_id = k.owner_actor_id
    AND m.scope_id = k.scope_id AND m.kind_id = k.kind_id AND m.state_key = k.state_key
   ORDER BY m.origin_server_ts DESC LIMIT 1)
 ) newest JOIN message target ON target.scope_id = k.scope_id AND target.id = newest.relation_id
) n
CROSS JOIN LATERAL (
 (SELECT m.id, m.tx, m.sender_id, m.relation_id, m.payload, m.created_at
  FROM message m
  CROSS JOIN LATERAL (
   SELECT target.origin_server_ts FROM message target WHERE target.scope_id = m.scope_id AND target.id = m.relation_id
   OFFSET 0
  ) target
  WHERE k.owner_actor_id IS NULL AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL
   AND m.scope_id = k.scope_id AND m.kind_id = k.kind_id AND m.state_key = k.state_key
   AND m.origin_server_ts >= n.since_ts
  ORDER BY target.origin_server_ts DESC, m.origin_server_ts DESC LIMIT 1)
 UNION ALL
 (SELECT m.id, m.tx, m.sender_id, m.relation_id, m.payload, m.created_at
  FROM message m
  CROSS JOIN LATERAL (
   SELECT target.origin_server_ts FROM message target WHERE target.scope_id = m.scope_id AND target.id = m.relation_id
   OFFSET 0
  ) target
  WHERE k.owner_actor_id IS NOT NULL AND m.owner_actor_id = k.owner_actor_id
   AND m.scope_id = k.scope_id AND m.kind_id = k.kind_id AND m.state_key = k.state_key
   AND m.origin_server_ts >= n.since_ts
  ORDER BY target.origin_server_ts DESC, m.origin_server_ts DESC LIMIT 1)
) c
WHERE NOT pg_visible_in_snapshot(c.tx, sqlc.arg(since_snapshot)::text::pg_snapshot)
ORDER BY k.scope_id, k.kind_id, k.owner_actor_id, k.state_key;
