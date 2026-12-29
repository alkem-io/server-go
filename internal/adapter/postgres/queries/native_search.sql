-- name: NativeSearchMessageIDsAfter :many
SELECT id FROM message
WHERE id>sqlc.arg(after)::uuid
ORDER BY id LIMIT sqlc.arg(page)::int;

-- name: NativeSearchProjectedMessages :many
-- The index worker and admitted reads both resolve the current live replacement by original key.
SELECT m.id, m.scope_id AS room_id, m.origin_server_ts,
       COALESCE(edit.id,m.id)::uuid AS revision_id, COALESCE(edit.payload->>'body',m.payload->>'body','')::text AS body
FROM unnest(sqlc.arg(ids)::uuid[]) requested(id)
CROSS JOIN LATERAL (
 SELECT m.* FROM message m JOIN attribute_type t ON t.id=m.kind_id
 WHERE m.id=requested.id AND m.owner_actor_id IS NULL
  AND t.namespace='native' AND t.kind='message' AND t.name IN ('text','media')
  AND m.payload @? '$.keyvalue() ? (@.key != "refs")' AND NOT message_redacted(m.id) OFFSET 0
) m
JOIN room r ON r.id=m.scope_id
JOIN entity e ON e.id=r.id AND e.authoring_scope_id IS NULL
LEFT JOIN LATERAL (
 SELECT e.id, e.payload
 FROM message e JOIN attribute_type t ON t.id=e.kind_id
 WHERE e.relation_id=m.id AND e.scope_id=m.scope_id AND e.relation_kind='replace'
  AND e.owner_actor_id IS NULL AND t.namespace='native' AND t.kind='message' AND t.name='replace'
  AND e.payload @? '$.keyvalue() ? (@.key != "refs")' AND NOT message_redacted(e.id)
 ORDER BY e.origin_server_ts DESC LIMIT 1
) edit ON true;

-- name: NativeSearchContextEdges :many
-- One bounded before/after range for each returned event, in its own admitted room.
SELECT wanted.event_id::uuid AS event_id, picked.id, picked.origin_server_ts
FROM ROWS FROM(unnest(sqlc.arg(event_ids)::uuid[]),unnest(sqlc.arg(room_ids)::uuid[]),
               unnest(sqlc.arg(positions)::bigint[])) AS wanted(event_id,room_id,at)
CROSS JOIN LATERAL (
 (SELECT m.id,m.origin_server_ts FROM message m JOIN attribute_type t ON t.id=m.kind_id
 WHERE m.scope_id=wanted.room_id AND m.origin_server_ts<wanted.at AND m.owner_actor_id IS NULL
  AND t.namespace='native' AND t.options->>'channel'='timeline'
 ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(before_count)::bigint)
 UNION ALL
 (SELECT m.id,m.origin_server_ts FROM message m JOIN attribute_type t ON t.id=m.kind_id
 WHERE m.scope_id=wanted.room_id AND m.origin_server_ts>wanted.at AND m.owner_actor_id IS NULL
  AND t.namespace='native' AND t.options->>'channel'='timeline'
 ORDER BY m.origin_server_ts LIMIT sqlc.arg(after_count)::bigint)
) picked
ORDER BY wanted.event_id, CASE WHEN picked.origin_server_ts<wanted.at THEN picked.origin_server_ts END DESC NULLS LAST,
 picked.origin_server_ts;
