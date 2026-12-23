-- name: LeaveNativeConversation :execrows
DELETE FROM credential AS c
USING room AS r, entity AS e, entity AS parent
WHERE r.id = sqlc.arg(room_id)::uuid AND e.id = r.id AND parent.id = e.parent_id
  AND r.kind IN ('direct', 'group') AND parent.entity_type = 'messaging'
  AND c.resource_id = r.id AND c.actor_id = bound_actor()
  AND EXISTS (
    SELECT FROM public.authz_evaluate(
      ARRAY[ROW(r.id, 'READ'::public.authz_privilege)::public.authz_demand], false
    ) AS verdict WHERE verdict.allowed
  );

-- name: RecordNativeConversationMembership :execrows
-- One member event per membership change the server makes: an addition's join, a departure's leave or ban.
INSERT INTO message(scope_id, kind_id, sender_id, state_key, payload, origin_server_ts)
SELECT sqlc.arg(room_id)::uuid, t.id, bound_actor(), sqlc.arg(member)::uuid::text, sqlc.arg(payload)::jsonb,
       greatest(floor(extract(epoch FROM now())*1000)::bigint,
                (SELECT max(m.origin_server_ts)+1 FROM message m WHERE m.scope_id=sqlc.arg(room_id)::uuid))
FROM attribute_type AS t
WHERE t.namespace = 'native' AND t.name = 'member' AND t.kind = 'message';
