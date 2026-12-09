-- name: ReadLibraryCatalogue :one
-- The innovation library's packs and hubs of one type (legacy library.service.ts:73-80,
-- 202-223 at 77fb57b60): the listed ones whose discovery scope is public that the caller may READ, promoted first (the
-- promote fact), then newest; with admin, the platform admin list: every one of the type, newest first,
-- admitted by the type's declared admin list privilege on the platform (legacy
-- platform.admin.resolver.fields.ts:105-150). Each term in the display name, the description or a tag; the exact total and
-- the page after the (unpromoted, created_at, id) cursor. The page's values come from the shared reader by id.
WITH gate AS MATERIALIZED (
 SELECT v.allowed FROM entity_type_config c,
  public.authz_evaluate(ARRAY[ROW(public.platform_id(),c.admin_list_privilege)::public.authz_demand],false) v(target,privilege,allowed,proofs)
 WHERE sqlc.arg(admin)::boolean AND c.entity_type=sqlc.arg(entity_type)::public.authz_entity_type
), host AS MATERIALIZED (
 SELECT a.id, a.parent_id=bound_actor() OR EXISTS(
  SELECT FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_id=a.parent_id AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())) AS associated
 FROM entity a WHERE a.id=sqlc.narg(account)::uuid AND a.entity_type='account'
), keys AS MATERIALIZED (
 SELECT e.id,e.created_at,e.entity_type,false AS associated FROM entity e
 WHERE sqlc.narg(account)::uuid IS NULL AND e.entity_type=sqlc.arg(entity_type)::public.authz_entity_type
  AND (NOT sqlc.arg(admin)::boolean OR (SELECT allowed FROM gate))
 UNION ALL
 SELECT e.id,e.created_at,e.entity_type,a.associated FROM host a
 JOIN entity e ON e.parent_id=a.id AND e.entity_type='innovation_pack'
), discovery AS MATERIALIZED (
 SELECT p.id,p.listed,p.discovery_scope FROM innovation_pack p
 WHERE p.id=ANY(ARRAY(SELECT k.id FROM keys k WHERE k.entity_type='innovation_pack'))
 UNION ALL
 SELECT h.id,h.listed,h.discovery_scope FROM innovation_hub h
 WHERE h.id=ANY(ARRAY(SELECT k.id FROM keys k WHERE k.entity_type='innovation_hub'))
), visible AS MATERIALIZED (
 SELECT k.id,k.created_at FROM keys k JOIN discovery d ON d.id=k.id
 WHERE (sqlc.narg(account)::uuid IS NULL AND (sqlc.arg(admin)::boolean OR d.listed AND d.discovery_scope='public'))
    OR (sqlc.narg(account)::uuid IS NOT NULL AND (d.discovery_scope='public' OR d.discovery_scope='own_organization' AND k.associated))
), promotion AS MATERIALIZED (
 SELECT f.entity_id FROM entity_fact f
 WHERE NOT sqlc.arg(admin)::boolean AND f.fact_id='promote' AND (f.value).boolean_value
 AND f.entity_id=ANY(ARRAY(SELECT id FROM visible))
), profiles AS MATERIALIZED (
 SELECT pr.entity_id,pr.display_name,pr.description
 FROM (SELECT ARRAY(SELECT id FROM visible ORDER BY id) AS ids) k JOIN profile pr
 ON pr.entity_id BETWEEN k.ids[1] AND k.ids[cardinality(k.ids)] AND pr.entity_id=ANY(k.ids)
), candidate AS MATERIALIZED (
 SELECT k.id,k.created_at,NOT sqlc.arg(admin)::boolean AND promote.entity_id IS NULL AS unpromoted
 FROM visible k JOIN profiles pr ON pr.entity_id=k.id LEFT JOIN promotion promote ON promote.entity_id=k.id
 WHERE NOT EXISTS(SELECT FROM unnest(sqlc.arg(terms)::text[]) term
  WHERE pr.display_name NOT ILIKE '%'||term||'%' AND COALESCE(pr.description,'') NOT ILIKE '%'||term||'%'
   AND NOT EXISTS(SELECT FROM label l JOIN choice v ON v.id=l.value_id JOIN choice_set cs ON cs.id=v.choice_set_id
    JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='tags'
    WHERE l.entity_id=k.id AND v.value ILIKE '%'||term||'%'))
), readable AS MATERIALIZED (
 SELECT c.id,c.created_at,c.unpromoted FROM candidate c WHERE sqlc.arg(admin)::boolean
 UNION ALL SELECT c.id,c.created_at,c.unpromoted FROM candidate c
 JOIN public.authz_evaluate(ARRAY(SELECT ROW(x.id,CASE WHEN sqlc.narg(account)::uuid IS NULL THEN 'READ' ELSE 'READ_META' END
  )::public.authz_demand FROM candidate x WHERE NOT sqlc.arg(admin)::boolean),false)
  v(target,privilege,allowed,proofs) ON v.target=c.id AND v.allowed
), page AS MATERIALIZED (
 SELECT r.id,r.created_at,r.unpromoted FROM readable r
 WHERE sqlc.narg(after_id)::uuid IS NULL OR r.unpromoted>sqlc.narg(after_unpromoted)::boolean
  OR r.unpromoted=sqlc.narg(after_unpromoted)::boolean AND (r.created_at,r.id)<(sqlc.narg(after_at)::timestamptz,sqlc.narg(after_id)::uuid)
 ORDER BY r.unpromoted,r.created_at DESC,r.id DESC LIMIT sqlc.arg(page)::integer
)
SELECT COALESCE((SELECT allowed FROM gate),NOT sqlc.arg(admin)::boolean)::boolean AS admitted,
 (SELECT count(*) FROM readable)::integer AS total,
 ARRAY(SELECT p.id FROM page p ORDER BY p.unpromoted,p.created_at DESC,p.id DESC)::uuid[] AS ids,
 ARRAY(SELECT p.created_at FROM page p ORDER BY p.unpromoted,p.created_at DESC,p.id DESC)::timestamptz[] AS created,
 ARRAY(SELECT p.unpromoted FROM page p ORDER BY p.unpromoted,p.created_at DESC,p.id DESC)::boolean[] AS unpromoted;

-- name: ReadCatalogueFaces :many
-- A page's packs' and hubs' host, discovery pair, subdomain and readable template count:
-- the host is the owner of the account the item is parented on (as a pack
-- template's provider); the pair and subdomain come from the table of each type the page holds, only when asked; the count
-- every template of the pack the caller may READ, classification included, in one verdict call over all
-- the packs' templates, made only when asked.
WITH item AS MATERIALIZED (
 SELECT p.id,p.entity_type,a.parent_id AS host FROM entity p JOIN entity a ON a.id=p.parent_id AND a.entity_type='account'
 WHERE p.id=ANY(sqlc.arg(ids)::uuid[])
), pair AS MATERIALIZED (
 SELECT k.id,k.listed,k.discovery_scope,NULL::text AS subdomain FROM innovation_pack k
 WHERE sqlc.arg(pair)::boolean AND EXISTS(SELECT FROM item i WHERE i.entity_type='innovation_pack') AND k.id=ANY(sqlc.arg(ids)::uuid[])
 UNION ALL SELECT k.id,k.listed,k.discovery_scope,k.subdomain FROM innovation_hub k
 WHERE sqlc.arg(pair)::boolean AND EXISTS(SELECT FROM item i WHERE i.entity_type='innovation_hub') AND k.id=ANY(sqlc.arg(ids)::uuid[])
), template AS MATERIALIZED (
 SELECT t.id,t.parent_id AS pack FROM item p JOIN entity t ON t.parent_id=p.id AND t.entity_type='template'
 WHERE sqlc.arg(count)::boolean
), readable AS MATERIALIZED (
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(t.id,'READ')::public.authz_demand FROM template t),false)
  v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT p.id,p.host,k.listed,k.discovery_scope,k.subdomain,count(r.target)::integer AS templates
FROM item p LEFT JOIN pair k ON k.id=p.id LEFT JOIN template t ON t.pack=p.id LEFT JOIN readable r ON r.target=t.id
GROUP BY p.id,p.host,k.listed,k.discovery_scope,k.subdomain;

-- name: ReadHubDetails :many
-- Selection and ordered references for the hub faces admitted by the shared page. Neither arm runs on another type.
WITH wanted AS MATERIALIZED (
 SELECT DISTINCT id FROM unnest(COALESCE(sqlc.arg(selection)::uuid[],'{}')||COALESCE(sqlc.arg(curated)::uuid[],'{}')) ids(id)
), admitted AS MATERIALIZED (
 SELECT id FROM wanted WHERE NOT sqlc.arg(verify_read)::boolean
 UNION ALL
 SELECT v.target FROM public.authz_evaluate(ARRAY(
  SELECT ROW(id,'READ')::public.authz_demand FROM wanted WHERE sqlc.arg(verify_read)::boolean),false) v
 WHERE sqlc.arg(verify_read)::boolean AND v.allowed
), curated AS MATERIALIZED (
 SELECT c.options#>'{curated,roles}' AS roles,c.options#>'{curated,target_types}' AS target_types
 FROM entity_type_config c WHERE c.entity_type='innovation_hub' AND cardinality(sqlc.arg(curated)::uuid[])>0
)
SELECT result.owner,result.selection,result.target,result.role,result.sort_order,result.is_actor
FROM (
 SELECT v.entity_id AS owner,v.value AS selection,NULL::uuid AS target,''::text AS role,0::integer AS sort_order,false AS is_actor
 FROM attribute_type a JOIN entity_attribute v ON v.attribute_type_id=a.id
 WHERE a.namespace='core' AND a.name='innovation_hub_settings' AND v.entity_id=ANY(sqlc.arg(selection)::uuid[]) AND v.entity_id IN (SELECT id FROM admitted)
 UNION ALL
 SELECT r.owner_entity_id,NULL::jsonb,r.target_entity_id,r.role,r.sort_order,(t.is_actor AND e.entity_type<>'space')::boolean
 FROM curated c JOIN entity_reference r ON r.owner_entity_id=ANY(sqlc.arg(curated)::uuid[]) AND c.roles ? r.role
 JOIN admitted h ON h.id=r.owner_entity_id
 JOIN entity e ON e.id=r.target_entity_id AND c.target_types ? e.entity_type::text
 JOIN entity_type_config t ON t.entity_type=e.entity_type
) result ORDER BY result.owner,result.sort_order,result.target;
