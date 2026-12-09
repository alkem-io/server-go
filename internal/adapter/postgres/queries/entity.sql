-- Entity spine queries.
-- Ancestor traversal is the authorization backbone: one recursive
-- CTE, no application-level iteration.

-- name: GetEntityByID :one
SELECT * FROM entity WHERE id = $1;

-- name: GetEntityAncestors :many
WITH RECURSIVE ancestors AS (
    SELECT e.id, e.entity_type, e.parent_id, e.handle, e.created_at, 0 AS depth
    FROM entity e
    WHERE e.id = $1
    UNION ALL
    SELECT e.id, e.entity_type, e.parent_id, e.handle, e.created_at, a.depth + 1
    FROM ancestors a
    CROSS JOIN LATERAL (
        SELECT id, entity_type, parent_id, handle, created_at FROM entity
        WHERE id = a.parent_id OFFSET 0
    ) e
    WHERE a.parent_id <> a.id -- the walk stops where parent_id = id
)
SELECT id, entity_type, parent_id, handle, created_at, depth::int AS depth
FROM ancestors
WHERE depth > 0
ORDER BY depth;
