-- name: ReadMyTasks :many
-- The effective viewer's open assigned tasks, keyed by its own labels (idx_label_actor).
-- One READ batch answers the candidates before the (due, id) keyset cut; undated tasks come last. A task's space is
-- its board's parent (tasks live only on a task_board, internal/app/content_create.go:626-629).
WITH mine AS MATERIALIZED (
 -- The viewer's own per-actor labels are read once; other actors' rows and other boards' choice sets are never read.
 SELECT l.entity_id,l.value_id FROM label l WHERE l.actor_id=bound_actor()
), assigned AS MATERIALIZED (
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
   (COALESCE(sqlc.narg(after_due)::timestamptz,'infinity'),sqlc.narg(after_id)::uuid))
), demands AS MATERIALIZED (
 SELECT array_agg(ROW(id,'READ')::public.authz_demand) AS ids FROM assigned HAVING count(*)>0
), readable AS MATERIALIZED (
 SELECT a.target FROM demands d CROSS JOIN LATERAL public.authz_evaluate(d.ids,false) a(target,privilege,allowed,proofs)
 WHERE a.allowed
)
SELECT a.id,a.due_at,a.space_id FROM assigned a JOIN readable r ON r.target=a.id
ORDER BY COALESCE(a.due_at,'infinity'),a.id LIMIT sqlc.arg(page_limit)::integer;
