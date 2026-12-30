-- name: ReadLibraryCatalogue :one
-- One round of an innovation library page of packs or hubs of one type (legacy library.service.ts:73-80,202-223 at
-- 77fb57b60): the listed ones whose discovery scope is public that the caller may READ, promoted first (the promote fact),
-- then newest; with admin, the platform admin list: every one of the type, newest first, admitted by the type's declared
-- admin list privilege on the platform (legacy platform.admin.resolver.fields.ts:105-150); with an account, its packs by
-- discovery under READ_META. Each term in the display name, the description or a tag. A round reads the first span rows
-- after the (unpromoted, created_at, id) cursor (#237): the promoted part from idx_entity_fact_promoted while the cursor
-- stands in it, and the rest (the admin list's one part, without the promoted ones) from idx_entity_catalogue_created or,
-- for an account, idx_entity_library_child_created, each stopped at the span; discovery, terms and verdicts decide those
-- rows only, and each source row is one item. The page's values come from the shared reader by id.
WITH gate AS MATERIALIZED (
 SELECT v.allowed FROM entity_type_config c,
  public.authz_evaluate(ARRAY[ROW(public.platform_id(),c.admin_list_privilege)::public.authz_demand],false) v(target,privilege,allowed,proofs)
 WHERE sqlc.arg(admin)::boolean AND c.entity_type=sqlc.arg(entity_type)::public.authz_entity_type
), host AS MATERIALIZED (
 SELECT a.id, a.parent_id=bound_actor() OR EXISTS(
  SELECT FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_id=a.parent_id AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())) AS associated
 FROM entity a WHERE a.id=sqlc.narg(account)::uuid AND a.entity_type='account'
), promoted AS MATERIALIZED (
 -- the type's promoted set, admin-curated and read once: the promoted part's source, and what the rest leaves out
 SELECT f.entity_id FROM entity_fact f
 WHERE NOT sqlc.arg(admin)::boolean AND f.fact_id='promote' AND (f.value).boolean_value
  AND f.entity_type=CASE WHEN sqlc.narg(account)::uuid IS NULL THEN sqlc.arg(entity_type)::public.authz_entity_type ELSE 'innovation_pack' END
), source AS (
 -- the promoted part from the cursor, when the cursor stands in it, and the rest from the cursor or from its top
 SELECT u.id,u.created_at,u.associated,u.unpromoted FROM (
  (SELECT e.id,e.created_at,COALESCE(a.associated,false) AS associated,false AS unpromoted
   FROM (SELECT e.id,e.created_at,e.parent_id FROM entity e WHERE e.id=ANY(ARRAY(SELECT f.entity_id FROM promoted f)) OFFSET 0) e
   LEFT JOIN host a ON true
   WHERE NOT COALESCE(sqlc.narg(after_unpromoted)::boolean,false) AND (sqlc.narg(account)::uuid IS NULL OR e.parent_id=a.id)
    AND (e.created_at,e.id)<(COALESCE(sqlc.narg(after_at)::timestamptz,'infinity'),COALESCE(sqlc.narg(after_id)::uuid,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
   ORDER BY e.created_at DESC,e.id DESC LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.id,e.created_at,false,NOT sqlc.arg(admin)::boolean FROM entity e
   WHERE sqlc.narg(account)::uuid IS NULL AND (NOT sqlc.arg(admin)::boolean OR (SELECT allowed FROM gate))
    -- the kinds' list lets a generic plan read idx_entity_catalogue_created, whose predicate it is
    AND e.entity_type=sqlc.arg(entity_type)::public.authz_entity_type AND e.entity_type IN ('innovation_pack','innovation_hub')
    AND e.id<>ALL(ARRAY(SELECT f.entity_id FROM promoted f)) -- a promoted one is listed once, in its own part
    AND (e.created_at,e.id)<(COALESCE(CASE WHEN sqlc.arg(admin)::boolean OR sqlc.narg(after_unpromoted)::boolean THEN sqlc.narg(after_at)::timestamptz END,'infinity'),
     COALESCE(CASE WHEN sqlc.arg(admin)::boolean OR sqlc.narg(after_unpromoted)::boolean THEN sqlc.narg(after_id)::uuid END,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
   ORDER BY e.created_at DESC,e.id DESC LIMIT sqlc.arg(span)::integer)
  UNION ALL
  (SELECT e.id,e.created_at,a.associated,NOT sqlc.arg(admin)::boolean FROM host a JOIN entity e ON e.parent_id=a.id AND e.entity_type='innovation_pack'
   WHERE e.id<>ALL(ARRAY(SELECT f.entity_id FROM promoted f))
    AND (e.created_at,e.id)<(COALESCE(CASE WHEN sqlc.arg(admin)::boolean OR sqlc.narg(after_unpromoted)::boolean THEN sqlc.narg(after_at)::timestamptz END,'infinity'),
     COALESCE(CASE WHEN sqlc.arg(admin)::boolean OR sqlc.narg(after_unpromoted)::boolean THEN sqlc.narg(after_id)::uuid END,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
   ORDER BY e.created_at DESC,e.id DESC LIMIT sqlc.arg(span)::integer)
 ) u ORDER BY u.unpromoted,u.created_at DESC,u.id DESC LIMIT sqlc.arg(span)::integer
), discovery AS (
 SELECT p.id,p.listed,p.discovery_scope FROM innovation_pack p WHERE p.id=ANY(ARRAY(SELECT s.id FROM source s))
 UNION ALL
 SELECT h.id,h.listed,h.discovery_scope FROM innovation_hub h WHERE h.id=ANY(ARRAY(SELECT s.id FROM source s))
), candidate AS (
 SELECT s.id FROM source s JOIN discovery d ON d.id=s.id JOIN profile pr ON pr.entity_id=s.id
 WHERE ((sqlc.narg(account)::uuid IS NULL AND (sqlc.arg(admin)::boolean OR d.listed AND d.discovery_scope='public'))
   OR (sqlc.narg(account)::uuid IS NOT NULL AND (d.discovery_scope='public' OR d.discovery_scope='own_organization' AND s.associated)))
  AND NOT EXISTS(SELECT FROM unnest(sqlc.arg(terms)::text[]) term
   WHERE pr.display_name NOT ILIKE '%'||term||'%' AND COALESCE(pr.description,'') NOT ILIKE '%'||term||'%'
    AND NOT EXISTS(SELECT FROM label l JOIN choice v ON v.id=l.value_id JOIN choice_set cs ON cs.id=v.choice_set_id
     JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='tags'
     WHERE l.entity_id=s.id AND v.value ILIKE '%'||term||'%'))
), listed AS (
 -- the admin list's rows need no verdict
 SELECT c.id FROM candidate c WHERE sqlc.arg(admin)::boolean
 UNION ALL
 SELECT v.target FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,CASE WHEN sqlc.narg(account)::uuid IS NULL THEN 'READ' ELSE 'READ_META' END
  )::public.authz_demand FROM candidate c WHERE NOT sqlc.arg(admin)::boolean),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT COALESCE((SELECT allowed FROM gate),NOT sqlc.arg(admin)::boolean)::boolean AS admitted,
 ARRAY(SELECT s.id FROM source s ORDER BY s.unpromoted,s.created_at DESC,s.id DESC)::uuid[] AS ids,
 ARRAY(SELECT s.created_at FROM source s ORDER BY s.unpromoted,s.created_at DESC,s.id DESC)::timestamptz[] AS created,
 ARRAY(SELECT s.unpromoted FROM source s ORDER BY s.unpromoted,s.created_at DESC,s.id DESC)::boolean[] AS unpromoted,
 ARRAY(SELECT l.id IS NOT NULL FROM source s LEFT JOIN listed l ON l.id=s.id ORDER BY s.unpromoted,s.created_at DESC,s.id DESC)::boolean[] AS listed;

-- name: ReadLibraryCatalogueTotal :one
-- A library list's exact total, read only when it is selected: every candidate of ReadLibraryCatalogue's list (its keys,
-- discovery and terms, promoted or not) that the caller may READ (READ_META for an account's packs; the admin list, which its
-- page round has admitted, counts every one).
WITH host AS MATERIALIZED (
 SELECT a.id, a.parent_id=bound_actor() OR EXISTS(
  SELECT FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_id=a.parent_id AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())) AS associated
 FROM entity a WHERE a.id=sqlc.narg(account)::uuid AND a.entity_type='account'
), keys AS MATERIALIZED (
 SELECT e.id,false AS associated FROM entity e
 WHERE sqlc.narg(account)::uuid IS NULL AND e.entity_type=sqlc.arg(entity_type)::public.authz_entity_type
  AND e.entity_type IN ('innovation_pack','innovation_hub')
 UNION ALL
 SELECT e.id,a.associated FROM host a JOIN entity e ON e.parent_id=a.id AND e.entity_type='innovation_pack'
), discovery AS (
 SELECT p.id,p.listed,p.discovery_scope FROM innovation_pack p WHERE p.id=ANY(ARRAY(SELECT k.id FROM keys k))
 UNION ALL
 SELECT h.id,h.listed,h.discovery_scope FROM innovation_hub h WHERE h.id=ANY(ARRAY(SELECT k.id FROM keys k))
), candidate AS MATERIALIZED (
 SELECT k.id FROM keys k JOIN discovery d ON d.id=k.id JOIN profile pr ON pr.entity_id=k.id
 WHERE ((sqlc.narg(account)::uuid IS NULL AND (sqlc.arg(admin)::boolean OR d.listed AND d.discovery_scope='public'))
   OR (sqlc.narg(account)::uuid IS NOT NULL AND (d.discovery_scope='public' OR d.discovery_scope='own_organization' AND k.associated)))
  AND NOT EXISTS(SELECT FROM unnest(sqlc.arg(terms)::text[]) term
   WHERE pr.display_name NOT ILIKE '%'||term||'%' AND COALESCE(pr.description,'') NOT ILIKE '%'||term||'%'
    AND NOT EXISTS(SELECT FROM label l JOIN choice v ON v.id=l.value_id JOIN choice_set cs ON cs.id=v.choice_set_id
     JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='tags'
     WHERE l.entity_id=k.id AND v.value ILIKE '%'||term||'%'))
)
SELECT CASE WHEN sqlc.arg(admin)::boolean THEN (SELECT count(*) FROM candidate)
 ELSE (SELECT count(*) FROM public.authz_evaluate(ARRAY(SELECT ROW(c.id,CASE WHEN sqlc.narg(account)::uuid IS NULL THEN 'READ' ELSE 'READ_META' END
  )::public.authz_demand FROM candidate c),false) v(target,privilege,allowed,proofs) WHERE v.allowed) END::integer AS total;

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
