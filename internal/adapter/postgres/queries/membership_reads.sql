-- name: GetMembershipActors :many
-- One round of a resource's roster in (display name, id) order after the cursor. The roster of a resource's roles needs
-- READ on it, as legacy's role-set holder lists (role.set.resolver.fields.ts:91-122); a role declaring a holder-list
-- privilege (platform and feature roles) needs that privilege too, both asked in one call. Display support is direct and
-- live; entry-role enforcement is write-only. A holder's name sits in another table than its credential, so a round reads
-- the holders' keys after the cursor and keeps the first span of them; supports, role rules, roles and each holder's own
-- READ_META (a face the viewer may not read never takes a slot) are read for the span only. membership_reads.go reads
-- rounds of first+1, then twice the last, until the page is full or a round returns fewer holders than its span (#237).
WITH span AS MATERIALIZED (
 SELECT h.actor_id,p.display_name
 FROM (SELECT DISTINCT c.actor_id FROM credential c WHERE c.resource_id=sqlc.arg(resource)::uuid
   AND (sqlc.narg(actor_type)::public.authz_entity_type IS NULL OR c.actor_type=sqlc.narg(actor_type)::public.authz_entity_type)
   AND (sqlc.narg(role)::public.authz_relation IS NULL OR c.role::public.authz_relation=sqlc.narg(role)::public.authz_relation)) h
 CROSS JOIN LATERAL (SELECT display_name FROM profile WHERE entity_id=h.actor_id OFFSET 0) p
 WHERE (sqlc.narg(terms)::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%')
  AND (p.display_name,h.actor_id)>(COALESCE(sqlc.narg(after_name)::text,''),
   COALESCE(sqlc.narg(after_id)::uuid,'00000000-0000-0000-0000-000000000000'::uuid))
 ORDER BY p.display_name,h.actor_id LIMIT sqlc.arg(span)::integer
), holders AS MATERIALIZED (
 SELECT c.actor_id,c.role,c.created_at,e.entity_type
 FROM public.authz_credential_supports(ARRAY(SELECT s.actor_id FROM span s ORDER BY s.actor_id))
  AS support(holder,relation,resource,credential_id,principal_path,valid_until)
 JOIN credential c ON c.id=support.credential_id JOIN entity e ON e.id=c.actor_id
 WHERE support.resource=sqlc.arg(resource)::uuid AND c.resource_id=sqlc.arg(resource)::uuid AND public.actor_active(support.holder)
), role_rules AS MATERIALIZED (
 -- a role's rule depends on the role and the holder's type only: resolved once per pair, never per member
 SELECT (k.demand).role AS role,((k.demand).actor_type).entity_type AS entity_type,(k.policy).holders_read_privilege AS holders_read_privilege
 FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(sqlc.arg(resource)::uuid,h.role,ROW('exact',h.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM holders h),false) AS k(demand,policy,admits)
), held AS MATERIALIZED (
 SELECT c.actor_id,c.role,c.created_at,rule.holders_read_privilege
 FROM holders c JOIN entity_type_config cfg ON cfg.entity_type=c.entity_type AND cfg.is_actor
 JOIN role_rules rule ON rule.role::text=c.role::text AND rule.entity_type=c.entity_type
 WHERE sqlc.narg(actor_type)::public.authz_entity_type IS NULL OR c.entity_type=sqlc.narg(actor_type)::public.authz_entity_type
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
 SELECT c.actor_id,
 array_agg(DISTINCT c.role::public.authz_relation ORDER BY c.role::public.authz_relation) AS roles,
 min(c.created_at)::timestamptz AS joined_at
 FROM held c
 WHERE (SELECT allowed FROM gate)
 AND (c.holders_read_privilege IS NULL OR c.holders_read_privilege IN (SELECT d.privilege FROM decisions d WHERE d.allowed))
 GROUP BY c.actor_id
 HAVING sqlc.narg(role)::public.authz_relation IS NULL
   OR bool_or(c.role::public.authz_relation=sqlc.narg(role)::public.authz_relation)
), faced AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(e.actor_id,'READ_META')::public.authz_demand FROM eligible e),false)
  v(target,privilege,allowed,proofs) WHERE v.allowed
), page AS MATERIALIZED (
 -- the span's holders with the roles of the eligible ones: each set is read once here, a join would read the roles again for each holder
 SELECT u.actor_id,max(u.display_name)::text AS display_name,max(u.roles)::public.authz_relation[] AS roles,max(u.joined_at)::timestamptz AS joined_at,
  bool_or(u.readable) AS readable
 FROM (SELECT s.actor_id,s.display_name,NULL::public.authz_relation[] AS roles,NULL::timestamptz AS joined_at,false AS readable FROM span s
  UNION ALL SELECT e.actor_id,NULL,e.roles,e.joined_at,e.actor_id IN (SELECT f.target FROM faced f) FROM eligible e) u
 GROUP BY u.actor_id HAVING count(u.display_name)>0
)
SELECT gate.allowed,page.actor_id,page.display_name,page.roles::public.authz_relation[] AS roles,page.joined_at,page.readable
FROM gate LEFT JOIN page ON gate.allowed
ORDER BY page.display_name,page.actor_id;

-- name: GetMembershipTotal :one
-- members' totalCount, run only when it is selected: every live holder the viewer may face, cursor-free, by the rounds' rule.
WITH live_assignments AS MATERIALIZED (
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
 SELECT (k.demand).role AS role,((k.demand).actor_type).entity_type AS entity_type,(k.policy).holders_read_privilege AS holders_read_privilege
 FROM authz_credential_role_selection(ARRAY(
  SELECT DISTINCT ROW(sqlc.arg(resource)::uuid,h.role,ROW('exact',h.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
  FROM holders h),false) AS k(demand,policy,admits)
), held AS MATERIALIZED (
 SELECT c.actor_id,c.role,rule.holders_read_privilege
 FROM holders c JOIN entity_type_config cfg ON cfg.entity_type=c.entity_type AND cfg.is_actor
 JOIN profile p ON p.entity_id=c.actor_id
 JOIN role_rules rule ON rule.role::text=c.role::text AND rule.entity_type=c.entity_type
 WHERE (sqlc.narg(actor_type)::public.authz_entity_type IS NULL OR c.entity_type=sqlc.narg(actor_type)::public.authz_entity_type)
 AND (sqlc.narg(terms)::text IS NULL OR p.display_name ILIKE '%'||sqlc.narg(terms)::text||'%')
), decisions AS MATERIALIZED (
 SELECT result.* FROM public.authz_evaluate(ARRAY(
  SELECT ROW(sqlc.arg(resource)::uuid,p.privilege)::public.authz_demand FROM (
   SELECT DISTINCT c.holders_read_privilege AS privilege FROM held c WHERE c.holders_read_privilege IS NOT NULL
  ) p ORDER BY p.privilege
 ),false) AS result(target,privilege,allowed,proofs)
), eligible AS MATERIALIZED (
 SELECT c.actor_id FROM held c
 WHERE c.holders_read_privilege IS NULL OR c.holders_read_privilege IN (SELECT d.privilege FROM decisions d WHERE d.allowed)
 GROUP BY c.actor_id
 HAVING sqlc.narg(role)::public.authz_relation IS NULL
   OR bool_or(c.role::public.authz_relation=sqlc.narg(role)::public.authz_relation)
)
SELECT count(*)::int AS total FROM public.authz_evaluate(ARRAY(
 SELECT ROW(e.actor_id,'READ_META')::public.authz_demand FROM eligible e),false) v(target,privilege,allowed,proofs)
WHERE v.allowed;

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
