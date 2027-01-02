-- name: ReadMyTasks :many
-- The effective viewer's open assigned tasks after the (due, id) keyset cut, undated tasks last. They are the viewer's own
-- keyed set, read once from its own labels (idx_label_actor); then each task's READ decides it before the page boundary in
-- spans taken in (due, id) order after the last span, page_limit doubling, until the page is full or the tasks end
-- (#237). A task's space is its board's parent (tasks live only on a task_board, internal/app/content_create.go:626-629).
WITH RECURSIVE mine AS MATERIALIZED (
 -- The viewer's own per-actor labels are read once; other actors' rows and other boards' choice sets are never read.
 SELECT l.entity_id,l.value_id FROM label l WHERE l.actor_id=bound_actor()
), assigned AS MATERIALIZED (
 SELECT DISTINCT p.id,p.due_at,COALESCE(p.due_at,'infinity') AS due,b.parent_id AS space_id
 FROM mine l
 JOIN choice c ON c.id=l.value_id
 JOIN choice_set cs ON cs.id=c.choice_set_id
  AND cs.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='assignee')
 JOIN post p ON p.id=l.entity_id AND p.content_kind='task'
 JOIN entity e ON e.id=p.id JOIN entity b ON b.id=e.parent_id
 LEFT JOIN choice col ON col.id=p.stage_id
 WHERE (col.settings->'is_done') IS DISTINCT FROM 'true'::jsonb
  AND (sqlc.narg(after_id)::uuid IS NULL OR (COALESCE(p.due_at,'infinity'),p.id)>
   (COALESCE(sqlc.narg(after_due)::timestamptz,'infinity'),sqlc.narg(after_id)::uuid))
), chunk(k,more,last_due,last_id,found,id,due_at,space_id) AS (
 -- the progress row (id NULL) carries the last task decided, whether its span was full and the readable count; the
 -- readable tasks ride beside it
 SELECT 0,true,'-infinity'::timestamptz,'00000000-0000-0000-0000-000000000000'::uuid,0::bigint,NULL::uuid,NULL::timestamptz,NULL::uuid
 UNION ALL
 SELECT w.k+1,x.n=(sqlc.arg(page_limit)::integer::bigint<<w.k),x.dues[x.n],x.ids[x.n],w.found+count(d.id) OVER (),d.id,d.due_at,d.space_id
 FROM chunk w CROSS JOIN LATERAL (
  SELECT count(*)::integer AS n,array_agg(y.id ORDER BY y.due,y.id) AS ids,array_agg(y.due ORDER BY y.due,y.id) AS dues,
   array_agg(y.due_at ORDER BY y.due,y.id) AS due_ats,array_agg(y.space_id ORDER BY y.due,y.id) AS spaces
  FROM (SELECT y.id,y.due,y.due_at,y.space_id FROM assigned y WHERE (y.due,y.id)>(w.last_due,w.last_id)
   ORDER BY y.due,y.id LIMIT sqlc.arg(page_limit)::integer::bigint<<w.k) y
 ) x CROSS JOIN LATERAL (
  SELECT NULL::uuid AS id,NULL::timestamptz AS due_at,NULL::uuid AS space_id
  UNION ALL
  SELECT c.id,x.due_ats[c.n],x.spaces[c.n] FROM unnest(x.ids::uuid[]) WITH ORDINALITY c(id,n)
  JOIN public.authz_evaluate(ARRAY(SELECT ROW(i,'READ')::public.authz_demand FROM unnest(x.ids::uuid[]) i),false) v(target,privilege,allowed,proofs)
   ON v.target=c.id WHERE v.allowed
 ) d
 WHERE w.id IS NULL AND w.more AND w.found<sqlc.arg(page_limit)::integer AND x.n>0
)
SELECT c.id::uuid AS id,c.due_at,c.space_id::uuid AS space_id FROM chunk c WHERE c.id IS NOT NULL
ORDER BY COALESCE(c.due_at,'infinity'),c.id LIMIT sqlc.arg(page_limit)::integer;
