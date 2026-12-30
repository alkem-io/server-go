-- name: ReadMyTasks :many
-- The effective viewer's open assigned tasks, keyed by its own labels (idx_label_actor), after the (due, id) keyset cut;
-- undated tasks come last. Each task's READ decides it before the page boundary, in chunks of page_limit doubling until
-- the page is full or the tasks end. A task's space is its board's parent (tasks live only on a task_board,
-- internal/app/content_create.go:626-629).
WITH RECURSIVE mine AS MATERIALIZED (
 -- The viewer's own per-actor labels are read once; other actors' rows and other boards' choice sets are never read.
 SELECT l.entity_id,l.value_id FROM label l WHERE l.actor_id=bound_actor()
), assigned AS MATERIALIZED (
 SELECT row_number() OVER (ORDER BY COALESCE(a.due_at,'infinity'),a.id) AS pos,a.id,a.due_at,a.space_id FROM (
  SELECT DISTINCT p.id,p.due_at,b.parent_id AS space_id
  FROM mine l
  JOIN choice c ON c.id=l.value_id
  JOIN choice_set cs ON cs.id=c.choice_set_id
   AND cs.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='assignee')
  JOIN post p ON p.id=l.entity_id AND p.content_kind='task'
  JOIN entity e ON e.id=p.id JOIN entity b ON b.id=e.parent_id
  LEFT JOIN choice col ON col.id=p.stage_id
  WHERE (col.settings->'is_done') IS DISTINCT FROM 'true'::jsonb
   AND (sqlc.narg(after_id)::uuid IS NULL OR (COALESCE(p.due_at,'infinity'),p.id)>
    (COALESCE(sqlc.narg(after_due)::timestamptz,'infinity'),sqlc.narg(after_id)::uuid))) a
), chunk(k,hi,found,pos) AS (
 -- the progress row (pos NULL) carries the decided span and the readable count; the readable tasks ride beside it
 SELECT 0,0::bigint,0::bigint,NULL::bigint
 UNION ALL
 SELECT w.k+1,w.hi+(sqlc.arg(page_limit)::integer::bigint<<w.k),w.found+count(d.pos) OVER (),d.pos
 FROM chunk w CROSS JOIN LATERAL (
  SELECT NULL::bigint AS pos
  UNION ALL
  SELECT c.pos FROM public.authz_evaluate(ARRAY(SELECT ROW(x.id,'READ')::public.authz_demand FROM assigned x
   WHERE x.pos>w.hi AND x.pos<=w.hi+(sqlc.arg(page_limit)::integer::bigint<<w.k)),false) v(target,privilege,allowed,proofs)
  JOIN assigned c ON c.id=v.target WHERE v.allowed) d
 WHERE w.pos IS NULL AND w.found<sqlc.arg(page_limit)::integer AND w.hi<(SELECT count(*) FROM assigned)
)
SELECT a.id,a.due_at,a.space_id FROM chunk w JOIN assigned a ON a.pos=w.pos
ORDER BY a.pos LIMIT sqlc.arg(page_limit)::integer;
