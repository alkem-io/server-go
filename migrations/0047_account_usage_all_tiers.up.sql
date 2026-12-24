-- Account usage counts every tier (server-go#389): account_entitlements returns every account entitlement whose usage
-- it counts (hosted Spaces, actors, catalogs), with quantity 0 where no plan grants it, as legacy's account licence carried
-- them (account.host.service.ts:69-118). A Space upgraded to Premium on an account without a Premium plan is then counted
-- as "1 of 0" instead of nowhere. An ungranted assistant token allowance stays absent: legacy read it as not granted, the
-- budget's default applies (assistant-budget.resource.ts:162-171). Only the grants step changes.
CREATE OR REPLACE FUNCTION public.account_entitlements(p_accounts uuid[])
RETURNS TABLE(account uuid, entitlement text, quantity integer, usage integer) LANGUAGE sql STABLE AS $$
  WITH requested AS MATERIALIZED (SELECT DISTINCT unnest(p_accounts) AS id),
  counted(source,step,agents) AS (VALUES ('hosted_root_spaces','spaces',false),('hosted_actors','children',true),('hosted_catalogs','children',false)), -- the usage sources counted here, each by its step
  catalogue AS MATERIALIZED (
    SELECT options->'entitlements' AS rules FROM entity_type_config WHERE entity_type='account'
  ), hosted AS MATERIALIZED (
    SELECT a.id AS account,s.id,e.entity_type::text AS kind
    FROM requested a
    CROSS JOIN LATERAL (SELECT s.id FROM space s WHERE s.account_id=a.id OFFSET 0) s
    CROSS JOIN LATERAL (SELECT e.entity_type FROM entity e WHERE e.id=s.id AND e.authoring_scope_id IS NULL OFFSET 0) e
  ), targets AS (
    SELECT id,'account'::authz_entity_type AS scope FROM requested
    UNION ALL SELECT id,'space'::authz_entity_type FROM hosted
  ), assigned AS MATERIALIZED (
    SELECT t.id,t.scope,p.entitlement,p.quantity,(SELECT rules FROM catalogue)->p.entitlement AS rule
    FROM targets t CROSS JOIN LATERAL (
      SELECT pa.plan_id FROM plan_assignment pa
      WHERE pa.target_entity_id=t.id AND (pa.expires_at IS NULL OR pa.expires_at>now()) OFFSET 0
    ) pa CROSS JOIN LATERAL (
      SELECT lp.id FROM license_plan lp WHERE lp.id=pa.plan_id AND lp.enabled AND lp.scope=t.scope OFFSET 0
    ) lp CROSS JOIN LATERAL (
      SELECT p.entitlement,p.quantity FROM plan_entitlement p WHERE p.plan_id=lp.id OFFSET 0
    ) p
  ), grants AS MATERIALIZED ( -- like legacy's account licence rows: 0 where no plan grants a counted entitlement
    SELECT r.id,c.key AS entitlement,c.value AS rule,k.step,k.agents,CASE WHEN count(a.id)>count(a.quantity) THEN NULL ELSE COALESCE(max(a.quantity),0) END AS quantity
    FROM requested r CROSS JOIN jsonb_each((SELECT rules FROM catalogue)) c LEFT JOIN counted k ON k.source=c.value#>>'{usage,source}' LEFT JOIN assigned a ON a.id=r.id AND a.scope='account' AND a.entitlement=c.key
    WHERE c.value->>'scope'='account' GROUP BY r.id,c.key,c.value,k.step,k.agents HAVING count(a.id)>0 OR k.step IS NOT NULL
  ), flags AS (
    SELECT DISTINCT ON (a.id) a.id,a.entitlement FROM assigned a
    WHERE a.scope='space' AND a.rule->>'scope'='space' AND a.rule ? 'usage_priority'
    ORDER BY a.id,(a.rule->>'usage_priority')::integer DESC,a.entitlement
  ), spaces AS (
    SELECT h.account,h.kind,f.entitlement,count(*)::integer AS used
    FROM hosted h LEFT JOIN flags f ON f.id=h.id
    GROUP BY h.account,h.kind,f.entitlement
  ), space_usage AS (
    SELECT g.id,g.entitlement,sum(s.used)::integer AS used
    FROM grants g JOIN spaces s ON s.account=g.id
    WHERE g.step='spaces'
      AND (SELECT options->'entitlement' FROM entity_type_config WHERE entity_type='space')->s.kind ? g.entitlement
      AND CASE WHEN g.rule#>'{usage,effective_entitlement}' IS NOT NULL
        THEN s.entitlement=g.rule#>>'{usage,effective_entitlement}' ELSE s.kind=g.rule#>>'{usage,kind}' END
    GROUP BY g.id,g.entitlement
  ), children AS (
    SELECT g.id,g.kind,g.agents,count(*) FILTER (WHERE NOT g.agents OR a.id IS NOT NULL)::integer AS used
    FROM (SELECT DISTINCT id,rule#>>'{usage,kind}' AS kind,agents FROM grants WHERE step='children') g
    CROSS JOIN LATERAL (
      SELECT e.id FROM entity e WHERE e.parent_id=g.id AND e.entity_type::text=g.kind OFFSET 0
    ) e LEFT JOIN LATERAL (SELECT a.id FROM agent a WHERE a.id=e.id AND g.agents OFFSET 0) a ON true
    GROUP BY g.id,g.kind,g.agents
  )
  SELECT g.id,g.entitlement,g.quantity,CASE g.step WHEN 'spaces' THEN COALESCE(s.used,0) WHEN 'children' THEN COALESCE(c.used,0) END
  FROM grants g LEFT JOIN space_usage s ON s.id=g.id AND s.entitlement=g.entitlement
  LEFT JOIN children c ON c.id=g.id AND c.kind=g.rule#>>'{usage,kind}' AND c.agents=g.agents
  ORDER BY g.id,g.entitlement
$$;
