-- name: ReadSpaceChildren :many
-- The direct child spaces of the selected spaces, in legacy's order (subspace.ordering.ts:19-36 at 29f3090c8): pinned
-- first, then sort order, then display name ignoring case. Each child's own face read decides whether it is shown.
SELECT e.parent_id AS parent,e.id AS child FROM entity e
JOIN space s ON s.id=e.id LEFT JOIN profile p ON p.entity_id=e.id
WHERE e.entity_type='space' AND e.parent_id=ANY(sqlc.arg(parents)::uuid[]) AND e.id<>e.parent_id
ORDER BY e.parent_id,COALESCE(s.pinned,false) DESC,s.sort_order,lower(p.display_name),e.id;
