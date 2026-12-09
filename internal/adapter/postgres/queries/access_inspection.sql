-- name: InspectAccess :one
-- Admission precedes validation, and only the inspected subject's
-- selected privileges and proofs use the admitted diagnostic read.
WITH admission AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM authz_evaluate(ARRAY[ROW(platform_id(),'PLATFORM_OPERATIONS_ADMIN')::public.authz_demand],false)
  v(target,privilege,allowed,proofs) WHERE v.allowed) AS admitted
), subject AS MATERIALIZED (
 SELECT a.admitted,CASE WHEN a.admitted THEN (
  SELECT authz_subject_row(sqlc.arg(actor)::uuid) FROM entity e WHERE e.id=sqlc.arg(target)::uuid
 ) END AS value FROM admission a
)
SELECT s.admitted::boolean,((s.value).actor IS NOT NULL)::boolean AS valid,
 COALESCE((s.value).live,false)::boolean AS live,
 COALESCE(CASE WHEN (s.value).live IS FALSE THEN (
   SELECT CASE
     WHEN e.entity_type='parked_actor' THEN (SELECT status FROM parked_actor WHERE id=e.id)
     WHEN e.entity_type IN ('service_actor','virtual_contributor') THEN (SELECT status FROM agent WHERE id=e.id)
   END FROM entity e WHERE e.id=(s.value).actor
 ) END,'')::text AS subject_state,
 CASE WHEN (s.value).live AND sqlc.arg(need_verdicts)::boolean THEN ARRAY(
 SELECT ROW(d.target,d.privilege,d.allowed,d.proofs)::public.authz_decision
 FROM authz_native_check(s.value,ARRAY(
   SELECT ROW(sqlc.arg(target)::uuid,p)::public.authz_demand FROM unnest(enum_range(NULL::public.authz_privilege)) p
 ),sqlc.arg(need_proofs)::boolean) d
 WHERE d.allowed ORDER BY d.privilege::text
 ) END::public.authz_decision[] AS decisions
FROM subject s;
