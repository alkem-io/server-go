-- name: GetMembershipActors :many
-- The roster of a resource's roles needs READ on it, as legacy's role-set holder lists
-- (role.set.resolver.fields.ts:91-122); a role declaring a holder-list privilege (platform and feature roles) needs that
-- privilege too, both asked once before any holder. Display support is direct and live; entry-role enforcement is
-- write-only. Each holder's own READ_META decides it before the page boundary, in chunks of page_size doubling until the
-- page is full or the holders end (actor_directory.sql's chunks), so a face the viewer may not read never takes a slot
-- and only the span the page needs is decided; with_total (totalCount selected) decides every holder for the
-- cursor-free count.
WITH RECURSIVE live_assignments AS MATERIALIZED (
 SELECT c.actor_id,c.resource_id,c.role,c.created_at
 FROM public.authz_credential_supports(ARRAY(
  SELECT DISTINCT actor_id FROM credential WHERE resource_id=sqlc.arg(resource)::uuid
   AND (sqlc.narg(actor_type)::public.authz_entity_type IS NULL OR actor_type=sqlc.narg(actor_type)::public.authz_entity_type)
  ORDER BY actor_id
 )) AS support(holder,relation,resource,credential_id,principal_path,valid_until) JOIN credential c ON c.id=support.credential_id

 WHERE support.resource=sqlc.arg(resource)::uuid AND public.actor_active(support.holder)
), holders AS MATERIALIZED (
 SELECT c.actor_id,c.role,c.created_at,e.entity_type FROM live_assignments c JOIN entity e ON e.id=c.actor_id
 WHERE c.resource_id=sqlc.arg(resource)::uuid
), role_rules AS MATERIALIZED (
 -- a role's rule depends on the role and the holder's type only: resolved once per pair, never per member
 SELECT (k.demand).role AS role,((k.demand).actor_type).entity_type AS entity_type,(k.policy).holders_read_privilege AS holders_read_privilege
 FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(sqlc.arg(resource)::uuid,h.role,ROW('exact',h.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM holders h),false) AS k(demand,policy,admits)
), held AS MATERIALIZED (
 SELECT c.actor_id,c.role,c.created_at,p.display_name,rule.holders_read_privilege
 FROM holders c JOIN entity_type_config cfg ON cfg.entity_type=c.entity_type AND cfg.is_actor
 JOIN profile p ON p.entity_id=c.actor_id
 JOIN role_rules rule ON rule.role::text=c.role::text AND rule.entity_type=c.entity_type
 WHERE (sqlc.narg(actor_type)::public.authz_entity_type IS NULL OR c.entity_type=sqlc.narg(actor_type)::public.authz_entity_type)
 AND (sqlc.narg(terms)::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%')
), decisions AS MATERIALIZED (
 SELECT result.* FROM public.authz_evaluate(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,p.privilege)::public.authz_demand FROM (
   SELECT 'READ'::public.authz_privilege AS privilege
   UNION SELECT c.holders_read_privilege FROM held c WHERE c.holders_read_privilege IS NOT NULL
  ) p ORDER BY p.privilege
 ),false) AS result(target,privilege,allowed,proofs)
), gate AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM decisions d WHERE d.privilege='READ' AND d.allowed) AS allowed
), eligible AS MATERIALIZED (
 SELECT c.actor_id,c.display_name,
 array_agg(DISTINCT c.role::public.authz_relation ORDER BY c.role::public.authz_relation) AS roles,
 min(c.created_at)::timestamptz AS joined_at
 FROM held c CROSS JOIN gate
 WHERE gate.allowed
 AND (c.holders_read_privilege IS NULL OR c.holders_read_privilege IN (SELECT d.privilege FROM decisions d WHERE d.allowed))
 GROUP BY c.actor_id,c.display_name
 HAVING sqlc.narg(role)::public.authz_relation IS NULL
   OR bool_or(c.role::public.authz_relation=sqlc.narg(role)::public.authz_relation)
), candidates AS MATERIALIZED (
 SELECT row_number() OVER (ORDER BY e.display_name,e.actor_id) AS pos,e.* FROM eligible e
 WHERE (e.display_name,e.actor_id)>(COALESCE(sqlc.narg(after_name)::text,''),
  COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'::uuid))
), chunk(k,hi,found,pos) AS (
 -- the progress row (pos NULL) carries the decided span and the readable count; the readable holders ride beside it
 SELECT 0,0::bigint,0::bigint,NULL::bigint
 UNION ALL
 SELECT w.k+1,w.hi+(sqlc.arg(page_size)::integer::bigint<<w.k),w.found+count(d.pos) OVER (),d.pos
 FROM chunk w CROSS JOIN LATERAL (
  SELECT NULL::bigint AS pos
  UNION ALL
  SELECT c.pos FROM authz_evaluate(ARRAY(SELECT ROW(c.actor_id,'READ_META')::public.authz_demand FROM candidates c
    WHERE c.pos>w.hi AND c.pos<=w.hi+(sqlc.arg(page_size)::integer::bigint<<w.k)),false) v(target,privilege,allowed,proofs)
  JOIN candidates c ON c.actor_id=v.target WHERE v.allowed) d
 WHERE w.pos IS NULL AND w.found<sqlc.arg(page_size)::integer::bigint AND w.hi<(SELECT count(*) FROM candidates)
), page AS (
 SELECT c.* FROM chunk w JOIN candidates c ON c.pos=w.pos ORDER BY c.pos LIMIT sqlc.arg(page_size)::integer
)
SELECT gate.allowed,(CASE WHEN sqlc.arg(with_total)::boolean THEN (SELECT count(*) FROM public.authz_evaluate(ARRAY(
  SELECT ROW(e.actor_id,'READ_META')::public.authz_demand FROM eligible e),false) v(target,privilege,allowed,proofs)
  WHERE v.allowed) ELSE 0 END)::int AS total,
 page.actor_id,page.display_name,page.roles::public.authz_relation[] AS roles,page.joined_at
FROM gate LEFT JOIN page ON true
ORDER BY page.display_name,page.actor_id;

-- name: GetRolePolicies :many
WITH resource AS (
 SELECT id,entity_type FROM entity WHERE id=sqlc.arg(resource)::uuid
), resolved AS MATERIALIZED (
 SELECT (rule.policy).role AS role,(rule.policy).actor_type AS actor_type,(rule.policy).entry_modes AS entry_modes,
  (rule.policy).min_holders::integer AS min_holders,(rule.policy).max_holders::integer AS max_holders,
  (rule.policy).count_scope AS count_scope,(rule.policy).holders_read_privilege AS holders_read_privilege
 FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(r.id,d.role,d.actor_type)::public.authz_credential_role_key FROM resource r
  JOIN credential_allowed_role d ON d.resource_type=r.entity_type),false) AS rule(demand,policy,admits)
 WHERE rule.admits
), decisions AS MATERIALIZED (
 SELECT result.* FROM public.authz_evaluate(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,p.privilege)::public.authz_demand
  FROM (SELECT 'READ'::public.authz_privilege AS privilege
    UNION SELECT holders_read_privilege FROM resolved WHERE holders_read_privilege IS NOT NULL) p
  ORDER BY p.privilege
 ),false) AS result(target,privilege,allowed,proofs)
), gate AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM decisions d WHERE d.target=sqlc.arg(resource)::uuid
   AND d.privilege='READ' AND d.allowed) AS allowed
), holder_assignments AS MATERIALIZED (
 SELECT support.holder,support.relation
 FROM public.authz_credential_supports(ARRAY(
  SELECT DISTINCT actor_id FROM credential WHERE resource_id=sqlc.arg(resource)::uuid ORDER BY actor_id
 )) AS support(holder,relation,resource,credential_id,principal_path,valid_until)
 WHERE support.resource=sqlc.arg(resource)::uuid AND public.actor_active(support.holder)
), holders AS MATERIALIZED (
 -- Distinct display holders; capacity admission counts raw assignments separately.
 SELECT h.relation AS role,a.entity_type,count(DISTINCT h.holder) AS holders
 FROM holder_assignments h JOIN entity a ON a.id=h.holder
 GROUP BY h.relation,a.entity_type
), policies AS MATERIALIZED (
 SELECT rule.role::public.authz_relation AS role,
 (rule.actor_type).mode::public.authz_actor_match AS actor_match,
 (rule.actor_type).entity_type::public.authz_entity_type AS actor_type,
 rule.entry_modes,rule.min_holders,rule.max_holders,
 COALESCE((SELECT sum(h.holders) FROM holders h WHERE h.role=rule.role::public.authz_relation
   AND (rule.count_scope='role' OR (rule.actor_type).mode='any' OR h.entity_type=(rule.actor_type).entity_type)),0)::bigint AS holders
 FROM resolved rule CROSS JOIN gate
 WHERE gate.allowed AND (rule.holders_read_privilege IS NULL OR EXISTS(SELECT FROM decisions d
   WHERE d.target=sqlc.arg(resource)::uuid AND d.privilege=rule.holders_read_privilege AND d.allowed))
)
SELECT gate.allowed,policies.role,policies.actor_match,policies.actor_type,policies.entry_modes::text[] AS entry_modes,
 policies.min_holders,policies.max_holders,policies.holders
FROM gate LEFT JOIN policies ON true
ORDER BY policies.role,policies.actor_match,policies.actor_type;
