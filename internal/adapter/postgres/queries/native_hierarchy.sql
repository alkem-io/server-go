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
