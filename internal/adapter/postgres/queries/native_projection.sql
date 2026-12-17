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
WITH RECURSIVE excluded AS MATERIALIZED (
 SELECT e.id FROM entity e
 CROSS JOIN LATERAL (SELECT kind FROM room WHERE id=e.id AND kind IN ('updates','comments') OFFSET 0) r
 CROSS JOIN LATERAL (SELECT id,parent_id FROM entity WHERE id=e.parent_id OFFSET 0) owner
 LEFT JOIN post p ON p.id=owner.id
 LEFT JOIN LATERAL (SELECT entity_type FROM entity WHERE id=owner.parent_id OFFSET 0) container ON true
 WHERE cardinality(sqlc.narg(excluded_content_categories)::text[])>0 AND e.entity_type='room'
 AND (CASE WHEN r.kind='updates' THEN 'updates'
           WHEN p.content_kind='event' THEN 'calendar_event'
           WHEN container.entity_type='forum_category' THEN 'discussion_forum'
           WHEN container.entity_type='post' THEN 'post'
           ELSE 'callout' END)=ANY(sqlc.narg(excluded_content_categories)::text[])
), root AS MATERIALIZED (
 SELECT e.id
 FROM entity e LEFT JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=e.id OFFSET 0) r ON true
 WHERE e.id=sqlc.narg(root_id)::uuid AND NOT EXISTS(SELECT FROM excluded x WHERE x.id=e.id)
 AND (r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
 AND EXISTS(SELECT FROM public.authz_evaluate(ARRAY[ROW(e.id,'READ')::public.authz_demand],false) v WHERE v.allowed)
), conversation_scope AS (
 -- Native web asks for its joined conversations plus explicitly open rooms. Take the same live credential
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
 AND NOT EXISTS(SELECT FROM excluded x WHERE x.id=s.id)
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
), numbered AS (
 SELECT d.id,d.privilege,(row_number() OVER (ORDER BY d.id,d.privilege)-1)/250 AS batch FROM demands d
), verdict AS MATERIALIZED (
 SELECT v.target,v.privilege
 FROM (SELECT array_agg(ROW(n.id,n.privilege)::public.authz_demand) AS requests FROM numbered n GROUP BY n.batch) b
 CROSS JOIN LATERAL public.authz_evaluate(b.requests,false) v(target,privilege,allowed,proofs)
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
)
SELECT n.id,n.entity_type::text AS entity_type,COALESCE(n.kind::text,'')::text AS kind,n.parent_id,n.created_at,
 n.is_space::boolean AS is_space,COALESCE(n.joined,false)::boolean AS joined,
 COALESCE(CASE WHEN ('displayName'=ANY(m.fields)) IS NOT TRUE THEN p.display_name END,'')::text AS name,
 COALESCE(CASE WHEN ('tagline'=ANY(m.fields)) IS NOT TRUE THEN p.tagline END,'')::text AS topic,
 COALESCE(edge.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS projected_parent,
 COALESCE(os.id,'00000000-0000-0000-0000-000000000000'::uuid) AS owning_space,
 COALESCE(avatar.id,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS avatar_locator
FROM targets t JOIN readable n ON n.id=t.id
LEFT JOIN LATERAL (SELECT p.display_name,p.tagline,p.avatar_file_id FROM profile p WHERE p.entity_id=n.id OFFSET 0) p ON true
LEFT JOIN masked m ON m.id=n.id
LEFT JOIN parent edge ON edge.target=n.id AND n.joined
LEFT JOIN owning_space own ON own.target=n.id AND NOT n.is_space
LEFT JOIN readable os ON os.id=own.id AND os.joined
LEFT JOIN LATERAL (
 SELECT l.id FROM link l WHERE l.owner_entity_id=n.id AND l.file_id=p.avatar_file_id
 AND l.role=public.link_protocol_role('mxc_avatar') AND ('avatar'=ANY(m.fields)) IS NOT TRUE
 AND EXISTS(SELECT FROM public.matrix_media_access(bound_actor(),l.uri) a WHERE a.can_read)
 OFFSET 0
) avatar ON true
ORDER BY n.id;
