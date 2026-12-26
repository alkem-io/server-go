-- name: ReadLiveAccess :many
-- One holders evaluation over the in-scope documents and the requested live actors; the requested pairs keep their verdicts.
WITH RECURSIVE pairs AS MATERIALIZED (
 SELECT DISTINCT unnest(sqlc.arg(document_ids)::uuid[]) AS document_id,
  unnest(sqlc.arg(actor_ids)::uuid[]) AS actor_id
), up AS (
 -- the requested documents' ancestors in one walk; the self-parented platform stops it
 SELECT id AS document_id,id,parent_id FROM entity WHERE id=ANY(sqlc.arg(document_ids)::uuid[])
 UNION ALL
 SELECT u.document_id,e.id,e.parent_id FROM up u CROSS JOIN LATERAL (
  SELECT id,parent_id FROM entity WHERE id=u.parent_id AND u.parent_id<>u.id OFFSET 0) e
), documents AS MATERIALIZED (
 SELECT p.document_id,d.id IS NOT NULL AS present,
  (sqlc.narg(subtree_id)::uuid IS NULL OR d.id IS NULL OR u.id IS NOT NULL) AS in_scope
 FROM (SELECT DISTINCT document_id FROM pairs) p LEFT JOIN document d ON d.id=p.document_id
 LEFT JOIN up u ON u.document_id=p.document_id AND u.id=sqlc.narg(subtree_id)::uuid
), expired AS MATERIALIZED (
 -- the requested actors that are expired guests, read by key once
 SELECT id FROM guest WHERE id=ANY(sqlc.arg(actor_ids)::uuid[]) AND expires_at<=now()
), verdicts AS MATERIALIZED (
 SELECT target::uuid AS document_id,actor::uuid AS actor_id,
  bool_or(privilege='READ')::boolean AS readable,bool_or(privilege='UPDATE_CONTENT')::boolean AS editable
 FROM public.authz_holders(
  ARRAY(SELECT document_id FROM documents WHERE present AND in_scope),'{READ,UPDATE_CONTENT}'::public.authz_privilege[],
  '{held,identity,audience}'::public.authz_subject_match[],
  ARRAY(SELECT DISTINCT p.actor_id FROM pairs p LEFT JOIN expired x ON x.id=p.actor_id WHERE x.id IS NULL)
 ) AS h(target,actor,privilege)
 GROUP BY 1,2
)
SELECT p.document_id::uuid,p.actor_id::uuid,
 (CASE WHEN NOT d.in_scope THEN 'unchanged'
       WHEN NOT coalesce(v.readable,false) THEN 'none'
       WHEN v.editable THEN 'edit' ELSE 'read' END)::text AS level
FROM pairs p JOIN documents d USING (document_id)
LEFT JOIN verdicts v ON v.document_id=p.document_id AND v.actor_id=p.actor_id;
