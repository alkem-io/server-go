-- name: NativeRosterRooms :many
-- Resolve the requested Matrix rooms and the viewer's current privileges in one bounded
-- verdict set. Discovery and explicit roster routes use the same READ admission.
WITH rooms AS MATERIALIZED (
  SELECT e.id, r.id IS NOT NULL AS has_timeline,
    (e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space,
    COALESCE(parent.entity_type='messaging' AND r.kind IN ('direct','group'),false) AS is_conversation,
    (r.kind='direct') IS TRUE AS is_direct
  FROM unnest(sqlc.arg(room_ids)::uuid[]) requested(id)
  CROSS JOIN LATERAL (SELECT id,parent_id,entity_type FROM entity WHERE id=requested.id OFFSET 0) e
  CROSS JOIN LATERAL (SELECT entity_type FROM entity WHERE id=e.parent_id OFFSET 0) parent
  LEFT JOIN LATERAL (SELECT id,kind FROM room WHERE id=e.id OFFSET 0) r ON true
  WHERE r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), demands AS (
  SELECT r.id,p.privilege::public.authz_privilege AS privilege
  FROM rooms r CROSS JOIN LATERAL (
    SELECT 'READ' AS privilege WHERE NOT sqlc.arg(read_checked)::boolean
    UNION ALL SELECT unnest(ARRAY['CREATE_MESSAGE','DELETE_MESSAGE']) WHERE r.has_timeline AND NOT sqlc.arg(anonymous)::boolean
    UNION ALL SELECT 'GRANT' WHERE r.is_conversation AND NOT sqlc.arg(anonymous)::boolean
  ) p
), numbered AS (
  SELECT id,privilege,(row_number() OVER (ORDER BY id,privilege)-1)/100 AS batch FROM demands
), granted AS MATERIALIZED (
  SELECT v.target,array_agg(v.privilege::text) AS privileges
  FROM (SELECT array_agg(ROW(n.id,n.privilege)::public.authz_demand) AS requests FROM numbered n GROUP BY n.batch) b
  CROSS JOIN LATERAL public.authz_evaluate(b.requests,false) v(target,privilege,allowed,proofs)
  WHERE v.allowed GROUP BY v.target
), public_read AS MATERIALIZED (
  SELECT answer.target,answer.allowed
  FROM (SELECT ARRAY(SELECT r.id FROM rooms r) AS ids WHERE sqlc.arg(world_readable)::boolean) d
  CROSS JOIN LATERAL public.authz_public_read(d.ids) answer(target,allowed)
)
SELECT r.id,r.has_timeline::boolean,r.is_space::boolean,r.is_conversation::boolean,r.is_direct::boolean,
  (CASE WHEN sqlc.arg(read_checked)::boolean THEN ARRAY['READ']::text[] ELSE ARRAY[]::text[] END
   || COALESCE(g.privileges,ARRAY[]::text[]))::text[] AS privileges,
  COALESCE(p.allowed,false)::boolean AS world_readable
FROM rooms r LEFT JOIN granted g ON g.target=r.id LEFT JOIN public_read p ON p.target=r.id ORDER BY r.id;

-- name: NativeRosterCandidates :many
-- The caller passes only READ-admitted rooms. A message establishes a poster
-- even if that actor can now only read; a reaction or redaction alone does not.
WITH kinds AS MATERIALIZED (
  SELECT array_agg(id) FILTER (WHERE name<>'member') AS posts,
    (array_agg(id) FILTER (WHERE name='member'))[1] AS member
  FROM attribute_type WHERE namespace='native' AND kind='message' AND name=ANY(
    CASE WHEN cardinality(sqlc.arg(projected_rooms)::uuid[])>0 OR cardinality(sqlc.arg(observed_rooms)::uuid[])>0
      THEN ARRAY['text','media','sticker','member']::text[] ELSE ARRAY['member']::text[] END)
), posters AS (
  SELECT m.scope_id,m.sender_id
  FROM message m
  WHERE cardinality(sqlc.arg(projected_rooms)::uuid[])>0 AND m.scope_id=ANY(sqlc.arg(projected_rooms)::uuid[])
    AND m.kind_id=ANY((SELECT posts FROM kinds)::uuid[])
    AND m.owner_actor_id IS NULL AND m.sender_id IS NOT NULL AND m.state_key IS NULL
  UNION SELECT a.scope_id,a.sender_id
  FROM ROWS FROM(unnest(sqlc.arg(observed_rooms)::uuid[]),unnest(sqlc.arg(observed_senders)::uuid[])) a(scope_id,sender_id)
  CROSS JOIN LATERAL (
    SELECT FROM message m WHERE m.scope_id=a.scope_id AND m.sender_id=a.sender_id
      AND m.kind_id=ANY((SELECT posts FROM kinds)::uuid[]) AND m.owner_actor_id IS NULL AND m.state_key IS NULL
    LIMIT 1
  ) matched
), conversation_members AS (
  SELECT DISTINCT c.resource_id,c.actor_id
  FROM credential c
  WHERE c.resource_id=ANY(sqlc.arg(conversation_rooms)::uuid[])
    AND c.role::public.authz_relation=ANY(ARRAY['member','admin']::public.authz_relation[])
    AND (c.expires_at IS NULL OR c.expires_at>now())
), conversation_states AS (
  SELECT DISTINCT ON (m.scope_id,m.state_key) m.scope_id,m.state_key::uuid AS actor_id,m.payload->>'membership' AS membership
  FROM message m
  WHERE m.scope_id=ANY(sqlc.arg(conversation_rooms)::uuid[]) AND m.kind_id=(SELECT member FROM kinds)
    AND m.owner_actor_id IS NULL AND m.state_key IS NOT NULL
  ORDER BY m.scope_id,m.state_key,m.origin_server_ts DESC
), members AS MATERIALIZED (
  -- Each current ban replaces the matching credential, and remains visible after the credential is gone.
  SELECT COALESCE(cm.resource_id,b.scope_id) AS scope_id,COALESCE(cm.actor_id,b.actor_id) AS actor_id,
    COALESCE(b.membership,'join') AS membership
  FROM conversation_members cm FULL JOIN (SELECT * FROM conversation_states WHERE membership='ban') b
    ON b.scope_id=cm.resource_id AND b.actor_id=cm.actor_id
  UNION ALL
  SELECT p.scope_id,p.sender_id,'join'::text
  FROM posters p LEFT JOIN LATERAL (
    SELECT m.payload->>'membership' AS membership
    FROM message m
    WHERE m.kind_id=(SELECT member FROM kinds) AND m.scope_id=p.scope_id AND m.state_key=p.sender_id::text
      AND m.owner_actor_id IS NULL
    ORDER BY m.origin_server_ts DESC LIMIT 1
  ) latest ON true
  WHERE latest.membership IS DISTINCT FROM 'leave'
)
SELECT m.scope_id::uuid AS room_id,m.actor_id::uuid AS actor_id,m.membership::text AS membership
FROM members m JOIN entity e ON e.id=m.actor_id JOIN entity_type_config cfg ON cfg.entity_type=e.entity_type
WHERE cfg.is_actor AND public.actor_active(m.actor_id)
ORDER BY m.scope_id,m.actor_id;

-- name: ReadNativeRosterHolders :many
-- The kernel's credential-only inverse lookup. The caller supplies READ-admitted
-- rooms; platform audience grants never enter the roster.
SELECT h.target::uuid AS room_id,h.actor::uuid AS actor_id,h.privilege::text AS privilege
FROM public.authz_holders(sqlc.arg(room_ids)::uuid[],ARRAY['DELETE_MESSAGE']::public.authz_privilege[],
  ARRAY['held']::public.authz_subject_match[]) h(target,actor,privilege)
UNION ALL
SELECT h.target::uuid AS room_id,h.actor::uuid AS actor_id,h.privilege::text AS privilege
FROM public.authz_holders(
  ARRAY(SELECT r.room_id FROM unnest(sqlc.arg(room_ids)::uuid[]) r(room_id)
        WHERE r.room_id=ANY(sqlc.arg(messaging_rooms)::uuid[])),
  ARRAY['GRANT']::public.authz_privilege[],ARRAY['held']::public.authz_subject_match[]
) h(target,actor,privilege);
