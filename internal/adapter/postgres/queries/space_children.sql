-- name: ReadSpaceChildren :many
-- The direct child spaces of the selected spaces, in legacy's order (subspace.ordering.ts:19-36 at 29f3090c8): pinned
-- first, then sort order, then display name ignoring case. Each child's own face read decides whether it is shown.
-- Each parent returns its first per_parent children, whose faces are then read: Space.subspaces shows at most its first
-- (alkem-io/server-go#237).
SELECT p.parent::uuid AS parent,c.child FROM unnest(sqlc.arg(parents)::uuid[]) p(parent)
CROSS JOIN LATERAL (
 SELECT e.id AS child,row_number() OVER (ORDER BY COALESCE(s.pinned,false) DESC,s.sort_order,lower(pr.display_name),e.id) AS n
 FROM entity e JOIN space s ON s.id=e.id LEFT JOIN profile pr ON pr.entity_id=e.id
 WHERE e.entity_type='space' AND e.parent_id=p.parent AND e.id<>e.parent_id
 ORDER BY n LIMIT sqlc.arg(per_parent)::bigint
) c
ORDER BY p.parent,c.n;
