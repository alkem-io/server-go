-- name: GetNativeWorldReadable :many
-- The fixed anonymous verdict annotates caller-selected IDs; it never selects content.
WITH ids AS (SELECT DISTINCT unnest(sqlc.arg(ids)::uuid[]) AS id), readable AS MATERIALIZED (
 SELECT (answer).target AS target,(answer).allowed AS allowed
 FROM public.authz_public_read(ARRAY(
   SELECT e.id FROM ids CROSS JOIN LATERAL (SELECT id FROM entity WHERE id=ids.id OFFSET 0) e
 )) answer(target,allowed)
)
SELECT ids.id::uuid AS room_id, COALESCE(readable.allowed,false)::boolean AS allowed
FROM ids LEFT JOIN readable ON readable.target=ids.id
OFFSET (SELECT count(*)*0 FROM readable);

-- name: NativeProjectedNodes :many
-- Admit an explicit root before descending. An exact-ID read still evaluates its projected ancestors.
WITH RECURSIVE root AS MATERIALIZED (
 SELECT e.id
 FROM entity e LEFT JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=e.id OFFSET 0) r ON true
 WHERE e.id=sqlc.narg(root_id)::uuid
 AND (r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
 AND EXISTS(SELECT FROM public.authz_evaluate(ARRAY[ROW(e.id,'READ')::public.authz_demand],false) v WHERE v.allowed)
), conversation_scope AS (
 -- Matrix sync asks for the reader's joined conversations plus the rooms it names. Take the same live credential
 -- used by the Joined test below, then authorize all candidates through the ordinary projection. The reader's room
 -- credentials drive; direct and group rooms exist only under the messaging umbrella.
 SELECT r.id
 FROM credential c
 CROSS JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=c.resource_id AND r.kind IN ('direct','group') OFFSET 0) r
 WHERE sqlc.narg(root_id)::uuid IS NULL AND sqlc.narg(conversation_rooms)::uuid[] IS NOT NULL
 AND c.actor_id=bound_actor() AND c.resource_type='room' AND c.role::text IN ('member','admin')
 AND (c.expires_at IS NULL OR c.expires_at>now())
 UNION
 SELECT id FROM unnest(sqlc.narg(conversation_rooms)::uuid[]) requested(id)
 WHERE sqlc.narg(root_id)::uuid IS NULL
), source AS (
 SELECT d.id,d.entity_type FROM root CROSS JOIN LATERAL entity_subtree(root.id) d(id,entity_type,depth)
 WHERE sqlc.narg(node_ids)::uuid[] IS NULL OR d.id=ANY(sqlc.narg(node_ids)::uuid[])
 UNION ALL SELECT e.id,e.entity_type FROM entity e WHERE sqlc.narg(root_id)::uuid IS NULL
 AND sqlc.narg(conversation_rooms)::uuid[] IS NULL AND e.id=ANY(sqlc.narg(node_ids)::uuid[])
 UNION ALL SELECT e.id,e.entity_type FROM entity e WHERE sqlc.narg(root_id)::uuid IS NULL
 AND sqlc.narg(conversation_rooms)::uuid[] IS NULL AND sqlc.narg(node_ids)::uuid[] IS NULL
 AND (e.entity_type='room' OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
 UNION ALL SELECT e.id,e.entity_type FROM conversation_scope s
 CROSS JOIN LATERAL (SELECT e.id,e.entity_type FROM entity e WHERE e.id=s.id OFFSET 0) e
), targets AS MATERIALIZED (
 SELECT s.id FROM source s LEFT JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=s.id OFFSET 0) r ON true
 WHERE (r.id IS NOT NULL OR s.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
), path(target,id,entity_type,parent_id,created_at,depth) AS (
 SELECT t.id,e.id,e.entity_type,e.parent_id,e.created_at,0 FROM targets t
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=t.id OFFSET 0) e
 UNION ALL
 SELECT p.target,e.id,e.entity_type,e.parent_id,e.created_at,p.depth+1 FROM path p
 CROSS JOIN LATERAL (SELECT e.* FROM entity e WHERE e.id=p.parent_id AND p.parent_id<>p.id OFFSET 0) e
), nodes AS MATERIALIZED (
 SELECT e.id,e.entity_type,e.parent_id,e.created_at,r.kind,
  (e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space
 FROM (SELECT DISTINCT p.id,p.entity_type,p.parent_id,p.created_at FROM path p) e
 LEFT JOIN LATERAL (SELECT r.id,r.kind FROM room r WHERE r.id=e.id OFFSET 0) r ON true
 WHERE r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), fields AS MATERIALIZED (
 SELECT n.id,f.field,f.privilege::public.authz_privilege AS privilege
 FROM nodes n JOIN ROWS FROM(unnest(sqlc.arg(field_types)::public.authz_entity_type[]),
  unnest(sqlc.arg(space_fields)::text[]),unnest(sqlc.arg(space_field_privileges)::text[]))
 AS f(entity_type,field,privilege) USING(entity_type)
 WHERE f.field IN ('displayName','tagline','avatar')
), demands AS (
 SELECT n.id,'READ'::public.authz_privilege AS privilege FROM nodes n
 UNION SELECT f.id,f.privilege FROM fields f
), verdict AS MATERIALIZED (
 SELECT v.target,v.privilege
 FROM public.authz_evaluate(ARRAY(SELECT ROW(d.id,d.privilege)::public.authz_demand FROM demands d),false)
  v(target,privilege,allowed,proofs)
 WHERE v.allowed
), readable AS MATERIALIZED (
 SELECT n.*,
  NOT sqlc.arg(anonymous)::boolean AND (n.kind IS NULL OR n.kind NOT IN ('direct','group') OR EXISTS (
   SELECT FROM credential c WHERE c.resource_id=n.id AND c.actor_id=bound_actor() AND c.role::text IN ('member','admin')
   AND (c.expires_at IS NULL OR c.expires_at>now()))) AS joined
 FROM nodes n JOIN verdict v ON v.target=n.id AND v.privilege='READ'
), parent AS (
 SELECT DISTINCT ON (p.target) p.target,p.id
 FROM path p JOIN readable r ON r.id=p.id AND r.is_space AND r.joined
 WHERE p.depth>0 ORDER BY p.target,p.depth
), owning_space AS (
 SELECT DISTINCT ON (p.target) p.target,p.id
 FROM path p JOIN nodes n ON n.id=p.id AND n.is_space
 WHERE p.depth>0
 ORDER BY p.target,p.depth
), masked AS (
 SELECT f.id,array_agg(f.field) AS fields FROM fields f LEFT JOIN verdict v ON v.target=f.id AND v.privilege=f.privilege
 WHERE v.target IS NULL GROUP BY f.id
), shown AS MATERIALIZED (
 -- each returned node's profile and the Matrix locator of its avatar when that field is not masked
 SELECT n.*,m.fields AS masked_fields,p.display_name,p.tagline,l.id AS locator
 FROM targets t JOIN readable n ON n.id=t.id
 LEFT JOIN LATERAL (SELECT p.display_name,p.tagline,p.avatar_file_id FROM profile p WHERE p.entity_id=n.id OFFSET 0) p ON true
 LEFT JOIN masked m ON m.id=n.id
 LEFT JOIN LATERAL (SELECT l.id FROM link l WHERE l.owner_entity_id=n.id AND l.file_id=p.avatar_file_id
  AND l.role=public.link_protocol_role('mxc_avatar') AND ('avatar'=ANY(m.fields)) IS NOT TRUE OFFSET 0) l ON true
), avatar AS MATERIALIZED (
 -- the file verdict of every shown avatar, one call for the statement and none without an avatar (#62)
 SELECT a.locator FROM (SELECT ARRAY(SELECT s.locator FROM shown s WHERE s.locator IS NOT NULL)::uuid[] AS ids) x
 CROSS JOIN LATERAL public.matrix_media_access(bound_actor(),x.ids) a(locator,file_id,can_read)
 WHERE cardinality(x.ids)>0 AND a.can_read
)
SELECT n.id,n.entity_type::text AS entity_type,COALESCE(n.kind::text,'')::text AS kind,n.parent_id,n.created_at,
 n.is_space::boolean AS is_space,COALESCE(n.joined,false)::boolean AS joined,
 COALESCE(CASE WHEN ('displayName'=ANY(n.masked_fields)) IS NOT TRUE THEN n.display_name END,'')::text AS name,
 COALESCE(CASE WHEN ('tagline'=ANY(n.masked_fields)) IS NOT TRUE THEN n.tagline END,'')::text AS topic,
 COALESCE(edge.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS projected_parent,
 -- the owning space counts when the reader has it readable and joined: one array of those spaces, built once (#62)
 COALESCE(CASE WHEN own.id=ANY(ARRAY(SELECT r.id FROM readable r WHERE r.is_space AND r.joined)) THEN own.id END,
  '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS owning_space,
 COALESCE(CASE WHEN n.locator IN (SELECT a.locator FROM avatar a) THEN n.locator END,
  '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS avatar_locator
FROM shown n
LEFT JOIN parent edge ON edge.target=n.id AND n.joined
LEFT JOIN owning_space own ON own.target=n.id AND NOT n.is_space
ORDER BY n.id;
