-- name: ProjectedDescendants :many
-- Expand the requested roots together (projection contract E1). The projection still decides READ.
WITH RECURSIVE down(root,id,entity_type,depth) AS (
 SELECT r.root,r.root,NULL::public.authz_entity_type,0 FROM unnest(sqlc.arg(roots)::uuid[]) r(root)
 UNION ALL
 SELECT d.root,e.id,e.entity_type,d.depth+1
 FROM down d CROSS JOIN LATERAL (
  SELECT id,entity_type FROM entity WHERE parent_id=d.id AND id<>parent_id OFFSET 0
 ) e
)
SELECT s.root::uuid AS root,s.id::uuid AS id
FROM down s
CROSS JOIN LATERAL (
 SELECT options#>'{messaging,matrix_space}'='true'::jsonb AS is_space
 FROM entity_type_config WHERE entity_type=s.entity_type OFFSET 0
) cfg
LEFT JOIN LATERAL (SELECT id FROM room WHERE id=s.id OFFSET 0) rm ON true
WHERE s.depth>0 AND (rm.id IS NOT NULL OR cfg.is_space);

-- name: NativeHierarchySpaces :many
-- The hierarchy's frame: the root (a room or Matrix space), the Matrix spaces below it with the nearest space above
-- each, and the continuation anchor when it is a room below it. Only these rows get a READ verdict; rooms are read
-- page by page (NativeHierarchyRooms). Visibility is the projection's: READ, and for direct and group rooms the
-- reader's live credential. An anonymous reader is never joined, so it gets the root alone and nothing is walked.
WITH RECURSIVE root AS MATERIALIZED (
 -- Admit the root before descending, as the projection does: an unreadable root returns no row and walks nothing.
 SELECT e.id,e.entity_type,e.created_at,(e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space
 FROM entity e LEFT JOIN LATERAL (SELECT r.id FROM room r WHERE r.id=e.id OFFSET 0) r ON true
 WHERE e.id=sqlc.arg(root_id)::uuid
 AND (r.id IS NOT NULL OR e.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]))
 AND EXISTS(SELECT FROM public.authz_evaluate(ARRAY[ROW(e.id,'READ')::public.authz_demand],false) v WHERE v.allowed)
), down(id,entity_type,created_at,space_parent,depth) AS (
 SELECT root.id,root.entity_type,root.created_at,NULL::uuid,0 FROM root
 UNION ALL
 SELECT e.id,e.entity_type,e.created_at,
  CASE WHEN d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[]) THEN d.id ELSE d.space_parent END,d.depth+1
 FROM down d CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE parent_id=d.id AND id<>parent_id OFFSET 0) e
 WHERE NOT sqlc.arg(anonymous)::boolean AND (SELECT r.is_space FROM root r)
), nodes AS MATERIALIZED (
 SELECT d.id,d.space_parent,d.created_at,d.depth,r.kind,
  (d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])) IS TRUE AS is_space
 FROM down d LEFT JOIN LATERAL (SELECT r.kind FROM room r WHERE r.id=d.id OFFSET 0) r ON true
 WHERE d.depth=0 OR d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
  OR (d.id=sqlc.narg(anchor_id)::uuid AND d.entity_type='room')
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(n.id,'READ')::public.authz_demand FROM nodes n),false)
  v(target,privilege,allowed,proofs)
 WHERE v.allowed
)
SELECT n.id,COALESCE(n.space_parent,'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS space_parent,n.created_at,
 n.is_space::boolean AS is_space,(n.depth=0)::boolean AS is_root,(n.is_space OR n.kind IS NOT NULL)::boolean AS projected,
 (n.id IN (SELECT r.target FROM readable r))::boolean AS readable,
 (NOT sqlc.arg(anonymous)::boolean AND (n.kind IS NULL OR n.kind NOT IN ('direct','group') OR held.id IS NOT NULL))::boolean AS joined
FROM nodes n
LEFT JOIN LATERAL (
 SELECT c.id FROM credential c WHERE c.resource_id=n.id AND c.actor_id=bound_actor() AND c.role::text IN ('member','admin')
 AND (c.expires_at IS NULL OR c.expires_at>now()) LIMIT 1
) held ON n.kind IN ('direct','group')
ORDER BY n.id;

-- name: NativeHierarchyRooms :many
-- The rooms whose nearest Matrix space above is one of the groups (a visible space and the hidden spaces that collapse
-- into it), each tagged with its group's owner position, in hierarchy order (owner, created_at, id) after the keyset
-- and cut to the span before any verdict: READ is asked for the span's rooms only. A NULL span reads them all. A room
-- entity without its room row is no projected room: it is returned, never visible.
WITH RECURSIVE down(owner,id,entity_type,created_at,depth) AS (
 SELECT g.owner,e.id,e.entity_type,e.created_at,0
 FROM ROWS FROM(unnest(sqlc.arg(groups)::uuid[]),unnest(sqlc.arg(owners)::bigint[])) g(id,owner)
 CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE id=g.id OFFSET 0) e
 UNION ALL
 SELECT d.owner,e.id,e.entity_type,e.created_at,d.depth+1
 FROM down d CROSS JOIN LATERAL (SELECT id,entity_type,created_at FROM entity WHERE parent_id=d.id AND id<>parent_id OFFSET 0) e
 WHERE d.depth=0 OR NOT d.entity_type=ANY(sqlc.arg(space_types)::public.authz_entity_type[])
), ordered AS (
 SELECT d.owner,d.id,d.created_at
 FROM down d
 WHERE d.depth>0 AND d.entity_type='room'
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
)
SELECT c.owner::bigint AS owner,c.id::uuid AS id,c.created_at::timestamptz AS created_at,
 (c.kind IS NOT NULL AND c.id IN (SELECT r.target FROM readable r)
  AND (c.kind NOT IN ('direct','group') OR held.id IS NOT NULL))::boolean AS visible
FROM candidates c
LEFT JOIN LATERAL (
 SELECT cr.id FROM credential cr WHERE cr.resource_id=c.id AND cr.actor_id=bound_actor() AND cr.role::text IN ('member','admin')
 AND (cr.expires_at IS NULL OR cr.expires_at>now()) LIMIT 1
) held ON c.kind IN ('direct','group')
ORDER BY c.owner,c.created_at,c.id;
