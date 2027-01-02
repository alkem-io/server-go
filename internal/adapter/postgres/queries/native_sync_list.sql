-- name: NativeSyncListRooms :many
-- A sliding sync's list candidates: the reader's joined conversations plus the rooms it names, subscribes to or holds,
-- each with what the lists filter and order by. Eligibility is the projection's own test (READ and, the reader being
-- authenticated, the joined rule); every candidate needs it, because each list carries a truthful count, m.direct names
-- every direct room and the long poll wakes on every eligible room. Names, avatars, heroes and every other per-room read
-- are made afterwards for the rooms inside the requested windows and the subscriptions only.
WITH held AS MATERIALIZED (
  -- The reader's live room credentials on direct and group rooms: the conversations it syncs, and the projection's
  -- joined test for those kinds (a credential's resource_type is its resource's entity type).
  SELECT r.id
  FROM credential c
  CROSS JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=c.resource_id AND r.kind IN ('direct','group') OFFSET 0) r
  WHERE c.actor_id=bound_actor() AND c.resource_type='room' AND c.role::text IN ('member','admin')
  AND (c.expires_at IS NULL OR c.expires_at>now())
), scope AS (
  SELECT id FROM held
  UNION
  SELECT id FROM unnest(sqlc.arg(requested)::uuid[]) requested(id)
), candidates AS MATERIALIZED (
  SELECT e.id,e.created_at,r.kind,r.pair_key,
    (e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space,
    COALESCE(parent.entity_type='messaging' AND r.kind IN ('direct','group'),false) AS is_conversation
  FROM scope s
  CROSS JOIN LATERAL (SELECT e.id,e.entity_type,e.parent_id,e.created_at FROM entity e WHERE e.id=s.id OFFSET 0) e
  CROSS JOIN LATERAL (SELECT p.entity_type FROM entity p WHERE p.id=e.parent_id OFFSET 0) parent
  LEFT JOIN LATERAL (SELECT r.kind,r.pair_key FROM room r WHERE r.id=e.id OFFSET 0) r ON true
  WHERE r.kind IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), readable AS MATERIALIZED (
  SELECT v.target
  FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,'READ')::public.authz_demand FROM candidates c),false)
    v(target,privilege,allowed,proofs)
  WHERE v.allowed
)
SELECT c.id,c.is_space::boolean AS is_space,c.is_conversation::boolean AS is_conversation,
       COALESCE(CASE WHEN c.is_conversation AND c.kind='direct' THEN CASE
         WHEN split_part(c.pair_key,':',1)::uuid=bound_actor() THEN split_part(c.pair_key,':',2)::uuid
         WHEN split_part(c.pair_key,':',2)::uuid=bound_actor() THEN split_part(c.pair_key,':',1)::uuid
       END END,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS direct_peer,
       COALESCE(latest.origin_server_ts,floor(extract(epoch FROM c.created_at)*1000)::bigint)::bigint AS activity
FROM candidates c
LEFT JOIN LATERAL (
  SELECT m.origin_server_ts
  FROM message m JOIN attribute_type t ON t.id=m.kind_id
  WHERE m.scope_id=c.id AND m.owner_actor_id IS NULL AND t.namespace='native' AND t.options->>'channel'='timeline'
  ORDER BY m.origin_server_ts DESC
  LIMIT 1
) latest ON c.kind IS NOT NULL
WHERE c.id IN (SELECT r.target FROM readable r)
AND (c.kind IS NULL OR c.kind NOT IN ('direct','group') OR c.id IN (SELECT h.id FROM held h))
ORDER BY c.id;
