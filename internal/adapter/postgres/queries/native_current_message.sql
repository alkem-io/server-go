-- name: NativeCurrentMessages :many
-- Explicit room/message pairs share the existing bound READ evaluator.
WITH refs AS MATERIALIZED (
  SELECT DISTINCT r.room_id, m.message_id
  FROM unnest(sqlc.arg(room_ids)::uuid[]) WITH ORDINALITY AS r(room_id, pos)
  JOIN unnest(sqlc.arg(message_ids)::uuid[]) WITH ORDINALITY AS m(message_id, pos) USING (pos)
), rooms AS MATERIALIZED (
  SELECT r.id, (row_number() OVER (ORDER BY r.id) - 1) / 100 AS batch
  FROM (SELECT DISTINCT room_id FROM refs) p JOIN room r ON r.id = p.room_id
  WHERE r.kind NOT IN ('direct', 'group') OR EXISTS (
    SELECT FROM credential c WHERE c.resource_id = r.id AND c.actor_id = bound_actor()
      AND c.role::text IN ('member', 'admin') AND (c.expires_at IS NULL OR c.expires_at > now())
  )
), readable AS MATERIALIZED (
  SELECT v.target
  FROM (SELECT array_agg(ROW(id, 'READ'::authz_privilege)::authz_demand) AS demands FROM rooms GROUP BY batch) b
  CROSS JOIN LATERAL public.authz_evaluate(b.demands, false) AS v(target, privilege, allowed, proofs)
  WHERE v.allowed
), admitted AS MATERIALIZED (
  SELECT p.room_id,p.message_id FROM refs p
  WHERE p.room_id=ANY(ARRAY(SELECT target FROM readable))
)
SELECT m.scope_id AS room_id, m.id AS message_id, removed.redacted::boolean AS redacted,
       (CASE WHEN NOT removed.redacted THEN COALESCE(edit.payload, m.payload) END)::jsonb AS payload
FROM admitted p
CROSS JOIN LATERAL (
  SELECT m.* FROM message m
  JOIN attribute_type t ON t.id = m.kind_id AND t.namespace = 'native' AND t.kind = 'message' AND t.name IN ('text', 'media')
  WHERE m.id = p.message_id AND m.scope_id = p.room_id AND m.owner_actor_id IS NULL OFFSET 0
) m
CROSS JOIN LATERAL (
  SELECT NOT (m.payload @? '$.keyvalue() ? (@.key != "refs")') OR message_redacted(m.id) AS redacted
) removed
LEFT JOIN LATERAL (
  SELECT e.payload
  FROM message e
  JOIN attribute_type et ON et.id = e.kind_id AND et.namespace = 'native' AND et.kind = 'message' AND et.name = 'replace'
  WHERE NOT removed.redacted AND e.scope_id = m.scope_id AND e.relation_id = m.id AND e.relation_kind = 'replace'
    AND e.owner_actor_id IS NULL AND e.payload @? '$.keyvalue() ? (@.key != "refs")' AND NOT message_redacted(e.id)
  ORDER BY e.origin_server_ts DESC
  LIMIT 1
) edit ON true;
