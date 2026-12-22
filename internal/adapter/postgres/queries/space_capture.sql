-- name: ReadSpaceCaptureKeys :many
-- Candidate keys only; the existing subtree reader owns visibility and profiles.
-- Cap the whole frontier at one key beyond the shared budget before loading faces.
-- The cap bounds the keys returned, not the rows read: to find them the probe may read all of one parent's
-- direct children, because the planner plans for an average parent and cannot know which one it is given.
SELECT e.id
FROM unnest(sqlc.arg(parents)::uuid[]) AS r(parent)
CROSS JOIN LATERAL (
 SELECT e.id FROM entity e
 WHERE e.parent_id=r.parent AND e.entity_type='space'
 ORDER BY e.id LIMIT sqlc.arg(max_keys)::bigint
) e
LIMIT sqlc.arg(max_keys)::bigint;
