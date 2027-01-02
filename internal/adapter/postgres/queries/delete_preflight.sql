-- name: DeletePreflightRows :many
-- deletePreflight(id): each declared delete_blocker_kind is one relation of the
-- node; its resource_kinds are the blocking targets' types. The gate is the source kind's declared parking authority;
-- READ masks live targets. One evaluator call also answers DELETE and READ_META on the complete blocker set.
-- For the bound deletion write the same decision returns every admitted knowledge user instead of public samples.
WITH node AS MATERIALIZED (
 SELECT e.id,e.entity_type,e.parent_id,
 CASE WHEN sqlc.arg(platform_parking_admin)::boolean THEN
   (c.options->'authority'->COALESCE(p.parked_from,e.entity_type)::text->>'admin')::public.authz_privilege
 WHEN c.options->'modes' ? e.entity_type::text THEN
   (c.options->'authority'->e.entity_type::text->>'scrub')::public.authz_privilege
 ELSE COALESCE(cancel.privilege,'DELETE'::public.authz_privilege) END AS gate,
 CASE WHEN sqlc.arg(platform_parking_admin)::boolean THEN platform_id() ELSE e.id END AS gate_target,
 sqlc.arg(platform_parking_admin)::boolean AND e.entity_type='parked_actor' AS parked_admin,
 -- a request is not removed by a generic delete: it ends through its lifecycle's CANCEL, available only in the states
 -- that declare it, under the privilege that edge declares
 (mr.id IS NULL OR cancel.kind IS NOT NULL) AS operable
 FROM entity e LEFT JOIN parked_actor p ON p.id=e.id
 LEFT JOIN membership_request mr ON mr.id=e.id
 LEFT JOIN lifecycle_transition cancel ON cancel.kind=mr.machine AND cancel.from_state=mr.state AND cancel.event='CANCEL' AND cancel.control='privilege'
 JOIN entity_type_config c ON c.entity_type='parked_actor'
 WHERE e.id=sqlc.arg(node)::uuid
  AND (NOT sqlc.arg(space_retirement)::boolean OR (e.entity_type='space' AND e.authoring_scope_id IS NULL))
), hosting_accounts AS MATERIALIZED (
 SELECT n.id FROM node n WHERE n.entity_type='account'
 UNION ALL SELECT a.id FROM node n JOIN entity a ON a.parent_id=n.id AND a.entity_type='account'
), last_holder_credentials AS MATERIALIZED (
 SELECT k.kind,c.resource_id,c.resource_type,c.role,n.id AS actor,
  ROW(c.resource_id,c.role,ROW('exact',n.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key AS demand
 FROM delete_blocker_kind k JOIN node n ON k.kind='LAST_HOLDER'
 JOIN credential c ON c.actor_id=n.id AND (c.expires_at IS NULL OR c.expires_at>now()) AND c.resource_type=ANY(k.resource_kinds)
 WHERE actor_active(n.id)
), holder_rules AS MATERIALIZED (
 SELECT p.demand FROM authz_credential_role_selection(ARRAY(SELECT demand FROM last_holder_credentials),false) AS p(demand,policy,admits)
 WHERE (p.policy).min_holders IS NOT NULL
), members AS MATERIALIZED (
 SELECT k.kind,e.id AS target,e.entity_type AS target_type FROM delete_blocker_kind k JOIN node n ON k.kind='CHILD_SPACES' AND n.entity_type='space'
 JOIN entity e ON e.parent_id=n.id AND e.id<>n.id AND e.entity_type=ANY(k.resource_kinds)
 UNION ALL SELECT k.kind,e.id,e.entity_type FROM delete_blocker_kind k JOIN hosting_accounts a ON k.kind='HOSTED'
 JOIN entity e ON e.parent_id=a.id AND e.entity_type=ANY(k.resource_kinds)
 UNION ALL SELECT k.kind,e.id,e.entity_type FROM delete_blocker_kind k JOIN hosting_accounts a ON k.kind='HOSTED'
 JOIN space s ON s.account_id=a.id JOIN entity e ON e.id=s.id AND e.entity_type=ANY(k.resource_kinds)
 -- each resource once where the live node holds a live role whose declared rule sets min_holders and no other live
 -- holder of that role exists
 UNION ALL SELECT DISTINCT c.kind,c.resource_id,c.resource_type FROM last_holder_credentials c
 JOIN holder_rules p USING(demand)
 WHERE NOT EXISTS(SELECT FROM credential o WHERE o.resource_id=c.resource_id
   AND o.role::text=c.role::text AND o.actor_id<>c.actor AND (o.expires_at IS NULL OR o.expires_at>now()) AND actor_active(o.actor_id))
 UNION ALL SELECT k.kind,g.id,g.entity_type
 FROM (SELECT kind,resource_kinds FROM delete_blocker_kind WHERE kind='KNOWLEDGE_USERS' OFFSET 0) k
 CROSS JOIN node n
 CROSS JOIN LATERAL (
  SELECT a.id,a.entity_type FROM agent a JOIN lifecycle_state l ON l.kind=a.machine AND l.state=a.status AND l.principal
  WHERE a.knowledge_kind='space' AND a.knowledge_entity_id=n.id AND a.entity_type=ANY(k.resource_kinds) OFFSET 0
 ) g
), allowed AS MATERIALIZED (
 SELECT d.target,d.privilege FROM authz_evaluate(ARRAY(
   SELECT ROW(n.id,'READ'::public.authz_privilege)::public.authz_demand FROM node n WHERE NOT n.parked_admin
   UNION SELECT ROW(n.gate_target,n.gate)::public.authz_demand FROM node n
   UNION SELECT ROW(m.target,v.p)::public.authz_demand FROM members m CROSS JOIN (VALUES ('DELETE'::public.authz_privilege),('READ_META')) v(p)
    WHERE NOT sqlc.arg(space_retirement)::boolean OR v.p='DELETE'
  ),false) AS d(target,privilege,allowed,proofs) WHERE d.allowed AND NOT sqlc.arg(system_park)::boolean
), judged AS (
 -- each member's verdicts from the one evaluated set, hashed once rather than rescanned per member (#62)
 SELECT m.*,(m.target IN (SELECT a.target FROM allowed a WHERE a.privilege='DELETE'))::boolean AS deletable,
  (m.target IN (SELECT a.target FROM allowed a WHERE a.privilege='READ_META'))::boolean AS faceable,
  (c.is_actor AND (c.options->>'boot_node') IS DISTINCT FROM 'true') AS actor
 FROM members m JOIN entity_type_config c ON c.entity_type=m.target_type
), samples AS (
 SELECT j.*,row_number() OVER (PARTITION BY j.kind,j.target_type ORDER BY j.deletable,j.target) AS rn FROM judged j
 WHERE (NOT sqlc.arg(space_retirement)::boolean AND j.faceable)
    OR (sqlc.arg(space_retirement)::boolean AND j.kind='KNOWLEDGE_USERS' AND j.deletable)
), groups AS (
 SELECT j.kind,j.target_type,count(*)::int AS total,count(*) FILTER (WHERE NOT j.deletable)::int AS unresolvable
 FROM judged j GROUP BY j.kind,j.target_type
), gate AS (
 -- The parking intent is visible to the holder of its gate, including guests who have no full READ on themselves.
 SELECT (sqlc.arg(system_park)::boolean AND EXISTS(SELECT FROM node)) OR EXISTS(SELECT FROM node n JOIN allowed a ON
   (NOT n.parked_admin AND a.target=n.id AND a.privilege='READ')
   OR ((n.parked_admin OR sqlc.arg(park_intent)::boolean) AND a.target=n.gate_target AND a.privilege=n.gate)) AS readable,
  (sqlc.arg(system_park)::boolean AND EXISTS(SELECT FROM node)) OR
  EXISTS(SELECT FROM node n JOIN allowed a ON a.target=n.gate_target AND a.privilege=n.gate) AS admitted
), owned AS (
 -- on the node's own account, whether an assignment carries an external reference;
 -- no row, so null, without an account of its own
 SELECT EXISTS(SELECT FROM plan_assignment p WHERE p.target_entity_id=a.id AND p.external_ref IS NOT NULL) AS linked
 FROM node n JOIN entity a ON a.parent_id=n.id AND a.id<>n.id AND a.entity_type='account'
)
SELECT gate.readable::boolean AS readable,gate.admitted::boolean AS admitted,COALESCE(n.operable,true)::boolean AS operable,n.parent_id,owned.linked AS subscription_linked,g.kind,g.target_type AS resource_kind,g.total,
 g.unresolvable,s.target AS sample,s.deletable,s.actor
FROM gate LEFT JOIN node n ON true LEFT JOIN owned ON true LEFT JOIN groups g ON gate.admitted
LEFT JOIN samples s ON s.kind=g.kind AND s.target_type=g.target_type
 AND (sqlc.arg(space_retirement)::boolean OR s.rn<=sqlc.arg(sample_limit)::integer)
ORDER BY g.kind,g.target_type,s.rn;
