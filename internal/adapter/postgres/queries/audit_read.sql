-- name: AuditEntriesPage :many
-- auditEntries: the gate LEFT JOIN page shape under the single gate, PLATFORM_AUDIT_READ
-- on the platform. Each category is read as declared (platform audit_categories.*.read: a subject filter when
-- subject_required; a category declaring a target other than the platform is not read), decided before the count and the
-- page. Each page row is the entry as stored with the keys to mask (READ_USER_PII on its subject refused), from the same
-- evaluator call; total counts the readable entries under the filters.
WITH readable AS MATERIALIZED (
 SELECT c.category,c.rule->'pii_keys' AS pii_keys
 FROM entity_type_config t CROSS JOIN LATERAL jsonb_each(t.options->'audit_categories') AS c(category,rule)
 WHERE t.entity_type='platform' AND COALESCE(c.rule->'read'->>'target','platform')='platform'
  AND (sqlc.narg(subject)::uuid IS NOT NULL OR NOT COALESCE((c.rule->'read'->>'subject_required')::boolean,true))
), filtered AS MATERIALIZED (
 SELECT a.id,a.created_at FROM audit_entry a JOIN readable r ON r.category=a.category
 WHERE (sqlc.narg(subject)::uuid IS NULL OR a.subject_id=sqlc.narg(subject)::uuid)
  AND (sqlc.narg(initiator)::uuid IS NULL OR a.initiator_id=sqlc.narg(initiator)::uuid)
  AND (sqlc.narg(category)::text IS NULL OR a.category=sqlc.narg(category)::text)
  AND (sqlc.narg(from_at)::timestamptz IS NULL OR a.created_at>=sqlc.narg(from_at)::timestamptz)
  AND (sqlc.narg(to_at)::timestamptz IS NULL OR a.created_at<sqlc.narg(to_at)::timestamptz)
), page AS MATERIALIZED (
 SELECT a.* FROM (SELECT f.id FROM filtered f
  WHERE sqlc.narg(after_created)::timestamptz IS NULL
   OR (f.created_at,f.id)<(sqlc.narg(after_created)::timestamptz,sqlc.narg(after_id)::uuid)
  ORDER BY f.created_at DESC,f.id DESC
  LIMIT CASE WHEN sqlc.arg(aggregate_only)::boolean THEN 0 ELSE sqlc.arg(page_size)::integer END) k JOIN audit_entry a ON a.id=k.id
), allowed AS MATERIALIZED (
 SELECT d.target,d.privilege FROM authz_evaluate(ARRAY(
   SELECT ROW(platform_id(),'PLATFORM_AUDIT_READ'::public.authz_privilege)::public.authz_demand
   UNION SELECT ROW(p.subject_id,'READ_USER_PII'::public.authz_privilege)::public.authz_demand FROM page p
    WHERE EXISTS(SELECT FROM entity e WHERE e.id=p.subject_id)
  ),false) AS d(target,privilege,allowed,proofs) WHERE d.allowed
), gate AS (
 SELECT EXISTS(SELECT FROM allowed a WHERE a.target=platform_id() AND a.privilege='PLATFORM_AUDIT_READ') AS allowed
), disclosed_page AS MATERIALIZED (
 SELECT p.*,v.target IS NULL AS masked FROM page p
 LEFT JOIN allowed v ON v.target=p.subject_id AND v.privilege='READ_USER_PII'
 WHERE (SELECT gate.allowed FROM gate)
), masks AS MATERIALIZED (
 SELECT r.category,ARRAY(SELECT jsonb_array_elements_text(r.pii_keys))::text[] AS pii_keys
 FROM readable r JOIN (SELECT DISTINCT p.category FROM disclosed_page p WHERE p.masked) category USING (category)
), report AS (
 -- Uses the same declared filtered set. The report never selects audit payloads.
 SELECT a.category,a.outcome,a.initiator_role,date_trunc('day',a.created_at,'UTC')::timestamptz AS day,
  count(*)::int AS entry_count,CASE WHEN GROUPING(a.category)=1 THEN count(DISTINCT a.subject_id)::int ELSE 0 END::int AS unique_subjects
 FROM filtered f JOIN audit_entry a ON a.id=f.id
 WHERE sqlc.arg(aggregate_only)::boolean AND (SELECT gate.allowed FROM gate)
 GROUP BY GROUPING SETS ((a.category,a.outcome,a.initiator_role,date_trunc('day',a.created_at,'UTC')),())
)
-- CASE keeps the count uncorrelated, so it scans filtered once for the admitted page.
SELECT gate.allowed::boolean AS allowed,CASE WHEN gate.allowed THEN (SELECT count(*) FROM filtered)::int ELSE 0 END AS total,
 p.id,p.category,p.action,p.initiator_id,p.initiator_role,p.effective_actor_id,p.subject_id,p.outcome,p.payload,p.correlation_id,p.created_at,
 -- the category's declared pii_keys, only when READ_USER_PII on the subject is refused: the keys Go masks
 CASE WHEN p.id IS NULL THEN '{}'::text[] WHEN p.masked THEN COALESCE(m.pii_keys,'{}') END::text[] AS pii_keys,
 0::int AS entry_count,0::int AS unique_subjects
FROM gate LEFT JOIN disclosed_page p ON gate.allowed LEFT JOIN masks m ON m.category=p.category
WHERE NOT sqlc.arg(aggregate_only)::boolean
UNION ALL
SELECT gate.allowed,0::int,NULL::uuid,r.category,NULL::text,NULL::uuid,r.initiator_role,NULL::uuid,NULL::uuid,r.outcome,
 NULL::jsonb,NULL::uuid,r.day,NULL::text[],COALESCE(r.entry_count,0)::int,COALESCE(r.unique_subjects,0)::int
FROM gate LEFT JOIN report r ON gate.allowed
WHERE sqlc.arg(aggregate_only)::boolean
ORDER BY created_at DESC,id DESC;
