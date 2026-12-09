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
