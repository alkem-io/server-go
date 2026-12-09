-- name: ReadSpaceEventWindow :many
-- The parent's own setting gates flagged events in direct children. The same selection applies at every depth.
WITH root AS MATERIALIZED (
 SELECT s.id,sqlc.arg(include_subspaces)::boolean AND COALESCE((s.settings->>'events_from_subspaces')::boolean,true) AS include_children
 FROM space s WHERE s.id=sqlc.arg(space)::uuid
), calendar_scope AS (
 SELECT id,false AS inherited FROM root
 UNION ALL
 SELECT e.id,true FROM root r
 CROSS JOIN LATERAL (SELECT e.id FROM entity e WHERE e.entity_type='space' AND e.parent_id=r.id AND e.id<>r.id OFFSET 0) e
 WHERE r.include_children
), windowed AS MATERIALIZED (
 SELECT p.id,s.id AS space_id,p.starts
 FROM calendar_scope s
 CROSS JOIN LATERAL (SELECT e.id FROM entity e WHERE e.entity_type='post' AND e.parent_id=s.id OFFSET 0) e
 CROSS JOIN LATERAL (SELECT p.id,COALESCE(p.starts_at,p.starts_on::timestamp AT TIME ZONE 'UTC')::timestamptz AS starts
  FROM post p WHERE p.id=e.id AND p.content_kind='event' AND (NOT s.inherited OR p.roll_up) OFFSET 0) p
 WHERE (sqlc.narg(from_at)::timestamptz IS NULL OR p.starts>sqlc.narg(from_at)::timestamptz)
  AND (sqlc.narg(to_at)::timestamptz IS NULL OR p.starts<sqlc.narg(to_at)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (p.starts,p.id)>(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
), demands AS MATERIALIZED (
 SELECT array_agg(ROW(id,'READ')::public.authz_demand) AS ids FROM windowed HAVING count(*)>0
), readable AS MATERIALIZED (
 SELECT a.target FROM demands d CROSS JOIN LATERAL public.authz_evaluate(
  d.ids || ROW(sqlc.arg(space)::uuid,'READ')::public.authz_demand,false) a(target,privilege,allowed,proofs)
 WHERE a.allowed
)
SELECT w.id,w.space_id,w.starts FROM windowed w JOIN readable a ON a.target=w.id
WHERE EXISTS(SELECT FROM readable scope WHERE scope.target=sqlc.arg(space)::uuid)
ORDER BY w.starts,w.id LIMIT sqlc.arg(page_limit)::integer;
