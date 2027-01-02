-- name: ProjectedDescendants :many
-- Expand the requested roots together (projection contract E1). The projection still decides READ.
WITH RECURSIVE down(root,id,entity_type,depth) AS (
 SELECT r.root,r.root,NULL::public.authz_entity_type,0 FROM unnest(sqlc.arg(roots)::uuid[]) r(root)
 UNION ALL
 SELECT d.root,e.id,e.entity_type,d.depth+1
 FROM down d CROSS JOIN LATERAL (
  SELECT id,entity_type FROM entity WHERE parent_id=d.id AND id<>parent_id OFFSET 0
 ) e
), space_types AS MATERIALIZED (
 -- The descendants' types Matrix shows as spaces, read once by those types.
 SELECT entity_type FROM entity_type_config
 WHERE entity_type=ANY(ARRAY(SELECT DISTINCT d.entity_type FROM down d WHERE d.depth>0))
  AND options#>'{messaging,matrix_space}'='true'::jsonb
)
SELECT s.root::uuid AS root,s.id::uuid AS id
FROM down s
LEFT JOIN LATERAL (SELECT id FROM room WHERE id=s.id OFFSET 0) rm ON true
WHERE s.depth>0 AND (rm.id IS NOT NULL OR s.entity_type=ANY(ARRAY(SELECT t.entity_type FROM space_types t)));

-- name: NativeHierarchyRoot :many
-- The hierarchy's root (a room or Matrix space) and the continuation anchor below it, with the nearest Matrix space
-- above the anchor that the reader sees. Only these rows and the spaces between the anchor and the root get a READ
-- verdict: the spaces below the root are read a level at a time (NativeHierarchySpaces) and the rooms a page at a time
-- (NativeHierarchyRooms). Visibility is the projection's: READ, and for direct and group rooms the reader's live
-- credential. An anonymous reader is never joined, so it gets the root alone and no anchor is looked up.
WITH RECURSIVE root AS MATERIALIZED (
 -- Admit the root first, as the projection does: an unreadable root returns no row and reads nothing below it.
 SELECT e.id,e.created_at,(e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space
 FROM entity e LEFT JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=e.id OFFSET 0) r ON true
 WHERE e.id=sqlc.arg(root_id)::uuid
 AND (r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
 AND EXISTS(SELECT FROM public.authz_evaluate(ARRAY[ROW(e.id,'READ')::public.authz_demand],false) v WHERE v.allowed)
), up(id,entity_type,parent_id,depth) AS (
 -- The anchor and its ancestors, up to the root or the platform (the one entity that is its own parent).
 SELECT e.id,e.entity_type,e.parent_id,0
 FROM root CROSS JOIN LATERAL (SELECT id,entity_type,parent_id FROM entity WHERE id=sqlc.narg(anchor_id)::uuid OFFSET 0) e
 WHERE root.is_space AND NOT sqlc.arg(anonymous)::boolean AND e.id<>root.id
 UNION ALL
 SELECT e.id,e.entity_type,e.parent_id,u.depth+1
 FROM up u CROSS JOIN LATERAL (SELECT id,entity_type,parent_id FROM entity WHERE id=u.parent_id OFFSET 0) e
 WHERE u.parent_id<>u.id AND u.id<>sqlc.arg(root_id)::uuid
), chain AS MATERIALIZED (
 SELECT u.id,u.depth FROM up u
 WHERE u.depth>0 AND u.id<>sqlc.arg(root_id)::uuid AND u.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), shown AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,'READ')::public.authz_demand FROM chain c),false)
  v(target,privilege,allowed,proofs)
 WHERE v.allowed
), anchor AS (
 -- The anchor hangs under the nearest space between it and the root that the reader sees, else under the root, as in
 -- the collapsed projection: a space the reader cannot see never leaves the statement.
 SELECT (array_agg(u.id) FILTER (WHERE u.depth=0))[1] AS id,
  COALESCE((SELECT c.id FROM chain c WHERE c.id IN (SELECT s.target FROM shown s) ORDER BY c.depth LIMIT 1),
   sqlc.arg(root_id)::uuid) AS space_parent
 FROM up u HAVING bool_or(u.id=sqlc.arg(root_id)::uuid)
), nodes AS MATERIALIZED (
 SELECT root.id,NULL::uuid AS space_parent,root.created_at,root.is_space,true AS is_root,r.kind
 FROM root LEFT JOIN LATERAL (SELECT r.kind FROM room r WHERE r.id=root.id OFFSET 0) r ON true
 UNION ALL
 SELECT e.id,a.space_parent,e.created_at,(e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE,false,r.kind
 FROM anchor a CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE id=a.id OFFSET 0) e
 LEFT JOIN LATERAL (SELECT r.kind FROM room r WHERE r.id=e.id OFFSET 0) r ON true
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(n.id,'READ')::public.authz_demand FROM nodes n),false)
  v(target,privilege,allowed,proofs)
 WHERE v.allowed
)
SELECT n.id,COALESCE(n.space_parent,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS space_parent,n.created_at,
 n.is_space::boolean AS is_space,n.is_root::boolean AS is_root,(n.is_space OR n.kind IS NOT NULL)::boolean AS projected,
 (n.id IN (SELECT r.target FROM readable r))::boolean AS readable,
 (NOT sqlc.arg(anonymous)::boolean AND (n.kind IS NULL OR n.kind NOT IN ('direct','group') OR held.id IS NOT NULL))::boolean AS joined
FROM nodes n
LEFT JOIN LATERAL (
 SELECT c.id FROM credential c WHERE c.resource_id=n.id AND c.actor_id=bound_actor() AND c.role::text IN ('member','admin')
 AND (c.expires_at IS NULL OR c.expires_at>now()) LIMIT 1
) held ON n.kind IN ('direct','group')
ORDER BY n.id;

-- name: NativeHierarchySpaces :many
-- The Matrix spaces whose nearest space above is one of the parents, with READ asked for them alone. The walk enters
-- only the entity types below which a Matrix space is declared (through, from entity_type_allowed_hierarchy), so it
-- reads no post, room or other content of the parents: each parent is probed once per such type (parents[i], types[i]).
WITH RECURSIVE down(parent,id,entity_type,created_at) AS (
 SELECT k.parent,e.id,e.entity_type,e.created_at
 FROM ROWS FROM(unnest(sqlc.arg(parents)::uuid[]),unnest(sqlc.arg(types)::public.authz_entity_type[])) k(parent,type)
 CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE entity_type=k.type AND parent_id=k.parent
  AND id<>parent_id OFFSET 0) e
 UNION ALL
 SELECT d.parent,e.id,e.entity_type,e.created_at
 FROM down d CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE parent_id=d.id AND id<>parent_id
  AND entity_type=ANY(sqlc.arg(through)::public.authz_entity_type[]) OFFSET 0) e
 WHERE NOT d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), spaces AS MATERIALIZED (
 SELECT d.parent,d.id,d.created_at FROM down d WHERE d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(s.id,'READ')::public.authz_demand FROM spaces s),false)
  v(target,privilege,allowed,proofs)
 WHERE v.allowed
)
SELECT s.parent::uuid AS parent,s.id::uuid AS id,s.created_at::timestamptz AS created_at,
 (s.id IN (SELECT r.target FROM readable r))::boolean AS readable
FROM spaces s
ORDER BY s.parent,s.id;

-- name: NativeHierarchyRooms :many
-- The rooms whose nearest Matrix space above is one of the groups (a visible space and the hidden spaces that collapse
-- into it), each tagged with its group's owner position, in hierarchy order (owner, created_at, id) after the keyset
-- and cut to the span before any verdict: READ is asked for the span's rooms only. A NULL span reads them all. The walk
-- enters only the entity types below which a room is declared without a Matrix space between (through), so it never
-- reads below a space or into content that holds no room. A span returns every room it read, flagged visible or not
-- (a room entity without its room row is never visible), for the store's round to keep its scan position and hand on
-- the visible ones alone; a read of them all returns the visible rooms only.
WITH RECURSIVE down(owner,id,entity_type,created_at) AS (
 SELECT g.owner,e.id,e.entity_type,e.created_at
 FROM ROWS FROM(unnest(sqlc.arg(groups)::uuid[]),unnest(sqlc.arg(owners)::bigint[])) g(id,owner)
 CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE parent_id=g.id AND id<>parent_id
  AND entity_type=ANY(sqlc.arg(through)::public.authz_entity_type[]) OFFSET 0) e
 UNION ALL
 SELECT d.owner,e.id,e.entity_type,e.created_at
 FROM down d CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE parent_id=d.id AND id<>parent_id
  AND entity_type=ANY(sqlc.arg(through)::public.authz_entity_type[]) OFFSET 0) e
), ordered AS (
 SELECT d.owner,d.id,d.created_at
 FROM down d
 WHERE d.entity_type='room'
 AND (sqlc.narg(after_owner)::bigint IS NULL
  OR (d.owner,d.created_at,d.id)>(sqlc.narg(after_owner)::bigint,sqlc.narg(after_created)::timestamptz,sqlc.narg(after_id)::uuid))
 ORDER BY d.owner,d.created_at,d.id
 LIMIT sqlc.narg(span)::bigint
), candidates AS MATERIALIZED (
 SELECT s.owner,s.id,s.created_at,r.kind
 FROM ordered s LEFT JOIN LATERAL (SELECT r.kind FROM room r WHERE r.id=s.id OFFSET 0) r ON true
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,'READ')::public.authz_demand FROM candidates c
  WHERE c.kind IS NOT NULL),false) v(target,privilege,allowed,proofs)
 WHERE v.allowed
), seen AS (
 SELECT c.owner,c.id,c.created_at,
  (c.kind IS NOT NULL AND c.id IN (SELECT r.target FROM readable r) AND (c.kind NOT IN ('direct','group') OR held.id IS NOT NULL)) AS visible
 FROM candidates c
 LEFT JOIN LATERAL (
  SELECT cr.id FROM credential cr WHERE cr.resource_id=c.id AND cr.actor_id=bound_actor() AND cr.role::text IN ('member','admin')
  AND (cr.expires_at IS NULL OR cr.expires_at>now()) LIMIT 1
 ) held ON c.kind IN ('direct','group')
)
SELECT s.owner::bigint AS owner,s.id::uuid AS id,s.created_at::timestamptz AS created_at,s.visible::boolean AS visible
FROM seen s WHERE s.visible OR sqlc.narg(span)::bigint IS NOT NULL
ORDER BY s.owner,s.created_at,s.id;
