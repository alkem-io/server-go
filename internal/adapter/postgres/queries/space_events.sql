-- name: ReadSpaceEventWindow :many
-- The parent's own setting gates flagged events in direct children. The same selection applies at every depth.
-- The space's READ admits the window; each event's READ decides it before the page boundary, in chunks of page_limit
-- doubling until the page is full or the events after the cursor end.
WITH RECURSIVE root AS MATERIALIZED (
 SELECT s.id,sqlc.arg(include_subspaces)::boolean AND COALESCE((s.settings->>'events_from_subspaces')::boolean,true) AS include_children
 FROM space s WHERE s.id=sqlc.arg(space)::uuid AND EXISTS(SELECT FROM public.authz_evaluate(
  ARRAY[ROW(sqlc.arg(space)::uuid,'READ')::public.authz_demand],false) a(target,privilege,allowed,proofs) WHERE a.allowed)
), calendar_scope AS (
 SELECT id,false AS inherited FROM root
 UNION ALL
 SELECT e.id,true FROM root r
 CROSS JOIN LATERAL (SELECT e.id FROM entity e WHERE e.entity_type='space' AND e.parent_id=r.id AND e.id<>r.id OFFSET 0) e
 WHERE r.include_children
), windowed AS MATERIALIZED (
 SELECT row_number() OVER (ORDER BY p.starts,p.id) AS pos,p.id,s.id AS space_id,p.starts
 FROM calendar_scope s
 CROSS JOIN LATERAL (SELECT e.id FROM entity e WHERE e.entity_type='post' AND e.parent_id=s.id OFFSET 0) e
 CROSS JOIN LATERAL (SELECT p.id,COALESCE(p.starts_at,p.starts_on::timestamp AT TIME ZONE 'UTC')::timestamptz AS starts
  FROM post p WHERE p.id=e.id AND p.content_kind='event' AND (NOT s.inherited OR p.roll_up) OFFSET 0) p
 WHERE (sqlc.narg(from_at)::timestamptz IS NULL OR p.starts>sqlc.narg(from_at)::timestamptz)
  AND (sqlc.narg(to_at)::timestamptz IS NULL OR p.starts<sqlc.narg(to_at)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (p.starts,p.id)>(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
), chunk(k,hi,found,pos) AS (
 -- the progress row (pos NULL) carries the decided span and the readable count; the readable events ride beside it
 SELECT 0,0::bigint,0::bigint,NULL::bigint
 UNION ALL
 SELECT w.k+1,w.hi+(sqlc.arg(page_limit)::integer::bigint<<w.k),w.found+count(d.pos) OVER (),d.pos
 FROM chunk w CROSS JOIN LATERAL (
  SELECT NULL::bigint AS pos
  UNION ALL
  SELECT c.pos FROM public.authz_evaluate(ARRAY(SELECT ROW(x.id,'READ')::public.authz_demand FROM windowed x
   WHERE x.pos>w.hi AND x.pos<=w.hi+(sqlc.arg(page_limit)::integer::bigint<<w.k)),false) v(target,privilege,allowed,proofs)
  JOIN windowed c ON c.id=v.target WHERE v.allowed) d
 WHERE w.pos IS NULL AND w.found<sqlc.arg(page_limit)::integer AND w.hi<(SELECT count(*) FROM windowed)
)
SELECT c.id,c.space_id,c.starts FROM chunk w JOIN windowed c ON c.pos=w.pos
ORDER BY c.pos LIMIT sqlc.arg(page_limit)::integer;
