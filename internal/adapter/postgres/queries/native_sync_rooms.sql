-- name: NativeSyncConversationRooms :many
-- The supplied joined IDs come from the native projection in this snapshot.
WITH joined AS MATERIALIZED (
  SELECT e.id,e.created_at,r.kind,r.pair_key,
    COALESCE(parent.entity_type='messaging' AND r.kind IN ('direct','group'),false)::boolean AS is_conversation
  FROM unnest(sqlc.arg(joined_ids)::uuid[]) ids(id)
  CROSS JOIN LATERAL (SELECT id,parent_id,created_at FROM entity WHERE id=ids.id OFFSET 0) e
  CROSS JOIN LATERAL (SELECT entity_type FROM entity WHERE id=e.parent_id OFFSET 0) parent
  LEFT JOIN room r ON r.id=e.id
), heroes AS MATERIALIZED (
  SELECT r.id AS room_id, roster.actor_id, roster.others, roster.joined_at
  FROM joined r
  CROSS JOIN LATERAL (
    SELECT member.actor_id, count(*) OVER () AS others, member.joined_at
    FROM (
      SELECT c.actor_id, min(c.created_at) AS joined_at
      FROM credential c
      WHERE c.resource_id = r.id AND c.actor_id <> bound_actor()
        AND c.role::text IN ('member','admin') AND (c.expires_at IS NULL OR c.expires_at > now()) AND public.actor_active(c.actor_id)
      GROUP BY c.actor_id
    ) member
    ORDER BY member.joined_at, member.actor_id
    LIMIT 5
  ) roster
  WHERE r.is_conversation
), profile_targets AS (
  SELECT h.actor_id FROM heroes h UNION SELECT bound_actor()
), readable_profiles AS MATERIALIZED (
  SELECT verdict.target
  FROM public.authz_evaluate(ARRAY(SELECT ROW(actor_id,'READ_META')::public.authz_demand FROM profile_targets),false)
   verdict(target,privilege,allowed,proofs)
  WHERE verdict.allowed
)
SELECT r.id, r.is_conversation::boolean AS is_conversation,
       COALESCE(viewer.display_name, '')::text AS viewer_name,
       COALESCE(CASE WHEN r.is_conversation AND r.kind = 'direct' THEN r.pair_key END, '')::text AS pair_key,
       COALESCE(h.actor_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS hero_actor,
       COALESCE(hero.display_name, '')::text AS hero_name,
       COALESCE(h.others, 0)::bigint AS others,
       COALESCE(latest.origin_server_ts, floor(extract(epoch FROM r.created_at)*1000)::bigint)::bigint AS activity
FROM joined r
LEFT JOIN readable_profiles own ON own.target = bound_actor()
LEFT JOIN profile viewer ON viewer.entity_id = own.target
-- A room's latest timeline activity: the timeline kinds are resolved once for the statement, so each room's messages
-- are read once, newest first on (scope_id, origin_server_ts), however many kinds attribute_type holds (#450).
LEFT JOIN LATERAL (
  SELECT m.origin_server_ts
  FROM message m
  WHERE sqlc.arg(sliding)::boolean AND m.scope_id=r.id AND m.owner_actor_id IS NULL
    AND m.kind_id=ANY(ARRAY(SELECT t.id FROM attribute_type t WHERE t.namespace='native' AND t.options->>'channel'='timeline'))
  ORDER BY m.origin_server_ts DESC
  LIMIT 1
) latest ON r.kind IS NOT NULL
LEFT JOIN heroes h ON h.room_id = r.id
LEFT JOIN readable_profiles allowed ON allowed.target = h.actor_id
LEFT JOIN profile hero ON hero.entity_id = allowed.target
ORDER BY r.id, h.joined_at, h.actor_id;
