-- name: ReadActivityPage :many
-- Authorize the scoped spaces in one evaluation before filtering the feed and cutting its keyset page.
WITH roots AS (
 -- A direct space feed can use the space's READ gate. A role-filtered dashboard always starts from live credentials.
 SELECT s.id FROM space s WHERE s.id=sqlc.narg(space)::uuid AND sqlc.narg(roles)::text[] IS NULL
 UNION
 SELECT c.resource_id FROM credential c
 WHERE c.actor_id=bound_actor() AND c.resource_type='space'
   AND (sqlc.narg(space)::uuid IS NULL OR sqlc.narg(roles)::text[] IS NOT NULL)
   AND (sqlc.narg(space)::uuid IS NULL OR c.resource_id=sqlc.narg(space)::uuid)
   AND (c.expires_at IS NULL OR c.expires_at>now())
   AND c.role::text=ANY(COALESCE(sqlc.narg(roles)::text[],ARRAY['member','lead','admin']))
), scopes AS (
 SELECT DISTINCT s.id FROM roots r CROSS JOIN LATERAL entity_subtree(r.id) s(id,entity_type,depth) WHERE s.entity_type='space'
), candidates AS MATERIALIZED (
 SELECT a.row_id,a.id,a.type,a.actor_id,a.subject_id,a.scope_id,a.payload,a.created_at
 FROM activity a JOIN scopes s ON s.id=a.scope_id
 WHERE a.visibility
  AND (sqlc.narg(mine)::boolean IS NULL OR (a.actor_id=bound_actor())=sqlc.narg(mine)::boolean)
  AND (sqlc.narg(types)::text[] IS NULL OR a.type=ANY(sqlc.narg(types)::text[]))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (a.type=ANY(sqlc.narg(exclude_types)::text[])))
  AND (sqlc.narg(after_created)::timestamptz IS NULL OR
    (a.created_at,a.row_id)<(sqlc.narg(after_created)::timestamptz,sqlc.narg(after_row)::bigint))
 ORDER BY a.created_at DESC,a.row_id DESC LIMIT sqlc.arg(page_limit)::integer
), readable AS MATERIALIZED (
 -- Batch both the containing space and the actual subject, bounded by the keyset page.
 SELECT v.target AS id FROM public.authz_evaluate(ARRAY(
   SELECT ROW(s.id,'READ')::public.authz_demand FROM (
    SELECT scope_id AS id FROM candidates UNION SELECT subject_id FROM candidates
   ) s
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT a.row_id,a.id,a.type,a.actor_id,a.subject_id,a.scope_id,a.payload,a.created_at,
 (scope.id IS NOT NULL AND subject.id IS NOT NULL)::boolean AS visible
FROM candidates a LEFT JOIN readable scope ON scope.id=a.scope_id LEFT JOIN readable subject ON subject.id=a.subject_id
ORDER BY a.created_at DESC,a.row_id DESC;
