-- name: ReadLiveAccess :many
-- One holders evaluation per in-scope document, with its own candidate actors.
WITH pairs AS MATERIALIZED (
 SELECT DISTINCT unnest(sqlc.arg(document_ids)::uuid[]) AS document_id,
  unnest(sqlc.arg(actor_ids)::uuid[]) AS actor_id
), documents AS MATERIALIZED (
 SELECT p.document_id,d.id IS NOT NULL AS present,
  (sqlc.arg(actor_scope)::boolean OR d.id IS NULL OR EXISTS(
   SELECT FROM entity_ancestors(d.id) a WHERE a.id=sqlc.arg(scope_id)::uuid
  )) AS in_scope
 FROM (SELECT DISTINCT document_id FROM pairs) p LEFT JOIN document d ON d.id=p.document_id
), candidates AS (
 SELECT p.document_id,array_agg(p.actor_id)::uuid[] AS actors
 FROM pairs p JOIN documents d USING (document_id)
 WHERE d.present AND d.in_scope
  AND NOT EXISTS(SELECT FROM guest g WHERE g.id=p.actor_id AND g.expires_at<=now())
  AND (NOT sqlc.arg(actor_scope)::boolean OR p.actor_id=sqlc.arg(scope_id)::uuid)
 GROUP BY p.document_id
), verdicts AS MATERIALIZED (
 SELECT c.document_id,h.actor_id,h.readable,h.editable
 FROM candidates c CROSS JOIN LATERAL (
  SELECT actor::uuid AS actor_id,
   bool_or(privilege='READ')::boolean AS readable,bool_or(privilege='UPDATE_CONTENT')::boolean AS editable
  FROM public.authz_holders(
   ARRAY[c.document_id],'{READ,UPDATE_CONTENT}'::public.authz_privilege[],
   '{held,identity,audience}'::public.authz_subject_match[],c.actors
  ) AS h(target,actor,privilege)
  GROUP BY 1
 ) h
)
SELECT p.document_id::uuid,p.actor_id::uuid,
 (CASE WHEN NOT d.in_scope OR (sqlc.arg(actor_scope)::boolean AND p.actor_id<>sqlc.arg(scope_id)::uuid) THEN 'unchanged'
       WHEN NOT coalesce(v.readable,false) THEN 'none'
       WHEN v.editable THEN 'edit' ELSE 'read' END)::text AS level
FROM pairs p JOIN documents d USING (document_id)
LEFT JOIN verdicts v ON v.document_id=p.document_id AND v.actor_id=p.actor_id;
