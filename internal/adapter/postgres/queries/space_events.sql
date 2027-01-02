-- name: ReadSpaceEventWindow :many
-- The parent's own setting gates flagged events in direct children. The same selection applies at every depth.
-- The space's READ admits the window. The window's events after the cursor are the calendar's own keyed set, read once
-- (each space's posts, idx_entity_type_parent); then each event's READ decides it before the page boundary in spans taken
-- in (starts, id) order after the last span, page_limit doubling, until the page is full or the events end (#237).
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
), events AS MATERIALIZED (
 SELECT p.id,s.id AS space_id,p.starts
 FROM calendar_scope s
 CROSS JOIN LATERAL (SELECT e.id FROM entity e WHERE e.entity_type='post' AND e.parent_id=s.id OFFSET 0) e
 CROSS JOIN LATERAL (SELECT p.id,COALESCE(p.starts_at,p.starts_on::timestamp AT TIME ZONE 'UTC')::timestamptz AS starts
  FROM post p WHERE p.id=e.id AND p.content_kind='event' AND (NOT s.inherited OR p.roll_up) OFFSET 0) p
 WHERE (sqlc.narg(from_at)::timestamptz IS NULL OR p.starts>sqlc.narg(from_at)::timestamptz)
  AND (sqlc.narg(to_at)::timestamptz IS NULL OR p.starts<sqlc.narg(to_at)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (p.starts,p.id)>(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid))
), chunk(k,more,last_starts,last_id,found,id,space_id,starts) AS (
 -- the progress row (id NULL) carries the last event decided, whether its span was full and the readable count; the
 -- readable events ride beside it
 SELECT 0,true,'-infinity'::timestamptz,'00000000-0000-0000-0000-000000000000'::uuid,0::bigint,NULL::uuid,NULL::uuid,NULL::timestamptz
 UNION ALL
 SELECT w.k+1,x.n=(sqlc.arg(page_limit)::integer::bigint<<w.k),x.starts[x.n],x.ids[x.n],w.found+count(d.id) OVER (),d.id,d.space_id,d.starts
 FROM chunk w CROSS JOIN LATERAL (
  SELECT count(*)::integer AS n,array_agg(y.id ORDER BY y.starts,y.id) AS ids,array_agg(y.space_id ORDER BY y.starts,y.id) AS spaces,
   array_agg(y.starts ORDER BY y.starts,y.id) AS starts
  FROM (SELECT y.id,y.space_id,y.starts FROM events y WHERE (y.starts,y.id)>(w.last_starts,w.last_id)
   ORDER BY y.starts,y.id LIMIT sqlc.arg(page_limit)::integer::bigint<<w.k) y
 ) x CROSS JOIN LATERAL (
  SELECT NULL::uuid AS id,NULL::uuid AS space_id,NULL::timestamptz AS starts
  UNION ALL
  SELECT c.id,x.spaces[c.n],x.starts[c.n] FROM unnest(x.ids::uuid[]) WITH ORDINALITY c(id,n)
  JOIN public.authz_evaluate(ARRAY(SELECT ROW(i,'READ')::public.authz_demand FROM unnest(x.ids::uuid[]) i),false) v(target,privilege,allowed,proofs)
   ON v.target=c.id WHERE v.allowed
 ) d
 WHERE w.id IS NULL AND w.more AND w.found<sqlc.arg(page_limit)::integer AND x.n>0
)
SELECT c.id::uuid AS id,c.space_id::uuid AS space_id,c.starts::timestamptz AS starts FROM chunk c WHERE c.id IS NOT NULL
ORDER BY c.starts,c.id LIMIT sqlc.arg(page_limit)::integer;
