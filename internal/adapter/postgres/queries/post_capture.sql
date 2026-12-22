-- name: ReadPostCaptureKeys :many
-- Candidate keys only. ReadPosts owns parent and post READ verdicts.
-- One key beyond the shared budget refuses the entire frontier. Ordering
-- is needed only for a complete batch, so cap before sorting.
-- The cap bounds the keys returned, not the rows read: to find them the probe may read all of one parent's
-- direct children, because the planner plans for an average parent and cannot know which one it is given.
SELECT batch.position,batch.id
FROM (
 SELECT r.position::integer AS position,e.id
 FROM unnest(sqlc.arg(parents)::uuid[]) WITH ORDINALITY AS r(parent,position)
 CROSS JOIN LATERAL (
  SELECT e.id FROM entity e
  WHERE e.entity_type='post' AND e.parent_id=r.parent
   AND e.id>(sqlc.arg(after_ids)::uuid[])[r.position::integer]
  ORDER BY e.id LIMIT (sqlc.arg(limits)::bigint[])[r.position::integer]
 ) e
 LIMIT sqlc.arg(max_keys)::bigint
) AS batch
ORDER BY batch.position,batch.id;
