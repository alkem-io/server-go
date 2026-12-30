-- name: ReadTemplates :many
-- The library's, a scope's and a scope's defaults' templates: the scope's own READ and READ_META, then the page after the
-- (created_at, id) cursor, newest first, each candidate's READ deciding it before the page boundary in chunks of the page
-- after the cursor doubling until the page is full or the candidates end, and the exact readable total only when asked
-- (the total and a list without a page decide every candidate in one span); the page's values come from the shared
-- reader by id. No scope is the public library: the
-- templates of listed packs whose discovery scope is public; each term in the display name, the description or a tag
-- (legacy library.service.ts:233-262,326-352 at 77fb57b60); an account scope, its packs' templates (the create
-- dialog's account source); any other scope its own templates; defaults, the templates the scope's slots and stages name.
WITH RECURSIVE input AS MATERIALIZED (
 SELECT sqlc.narg(scope)::uuid AS scope,sqlc.narg(kinds)::text[]::public.authz_entity_kind[] AS kinds,sqlc.arg(terms)::text[] AS terms,
  sqlc.arg(defaults)::boolean AS defaults,sqlc.narg(after_at)::timestamptz AS after_at,sqlc.narg(after_id)::uuid AS after_id,
  sqlc.narg(page)::integer AS page,sqlc.arg(total)::boolean AS total,
  COALESCE(a.entity_type='account',false) AS account,a.parent_id AS host
 FROM (SELECT sqlc.narg(scope)::uuid AS id) s LEFT JOIN LATERAL (
  SELECT e.entity_type,e.parent_id FROM entity e WHERE e.id=s.id OFFSET 0
 ) a ON true
), account_host AS MATERIALIZED (
 SELECT i.scope,i.host=bound_actor() OR EXISTS(
  SELECT FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_id=i.host AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())) AS associated
 FROM input i WHERE i.account AND NOT i.defaults
), slot AS MATERIALIZED (
 -- slot defaults are template_default rows; a stage's default is its stage_template_default row
 SELECT d.slot::text AS slot,NULL::uuid AS stage_id,NULL::text AS stage_name,d.template_id
 FROM input i JOIN template_default d ON d.owner_entity_id=i.scope WHERE i.defaults
 UNION ALL
 SELECT 'stage',sd.stage_id,v.value,sd.template_id FROM input i JOIN choice_set cs ON cs.owner_entity_id=i.scope
  JOIN choice v ON v.choice_set_id=cs.id JOIN stage_template_default sd ON sd.stage_id=v.id WHERE i.defaults
), pack_keys AS MATERIALIZED (
 SELECT e.id,a.associated FROM account_host a JOIN entity e ON e.parent_id=a.scope AND e.entity_type='innovation_pack'
 UNION ALL
 SELECT e.id,false FROM input i JOIN entity e ON e.entity_type='innovation_pack' WHERE i.scope IS NULL
), packs AS MATERIALIZED (
 SELECT p.id,p.listed,p.discovery_scope FROM innovation_pack p WHERE p.id=ANY(ARRAY(SELECT id FROM pack_keys))
), parent AS MATERIALIZED (
 SELECT i.scope AS id FROM input i WHERE i.scope IS NOT NULL AND NOT i.account AND NOT i.defaults
 UNION ALL
 SELECT p.id FROM input i CROSS JOIN pack_keys k JOIN packs p ON p.id=k.id
 WHERE p.discovery_scope='public' AND (i.scope IS NOT NULL OR p.listed)
    OR p.discovery_scope='own_organization' AND k.associated
), keys AS MATERIALIZED (
 SELECT e.id,e.created_at FROM entity e
 WHERE e.parent_id=ANY(ARRAY(SELECT id FROM parent)) AND e.entity_type='template' AND e.id<>e.parent_id
 UNION
 SELECT e.id,e.created_at FROM entity e WHERE e.id=ANY(ARRAY(SELECT template_id FROM slot))
), typed AS MATERIALIZED (
 SELECT t.id FROM template t CROSS JOIN input i
 WHERE t.id=ANY(ARRAY(SELECT id FROM keys)) AND (i.kinds IS NULL OR t.kind=ANY(i.kinds))
), profiles AS MATERIALIZED (
 SELECT pr.entity_id,pr.display_name,pr.description
 FROM (SELECT ARRAY(SELECT id FROM typed ORDER BY id) AS ids) k JOIN profile pr
 ON pr.entity_id BETWEEN k.ids[1] AND k.ids[cardinality(k.ids)] AND pr.entity_id=ANY(k.ids)
), eligible AS MATERIALIZED (
 SELECT k.id,k.created_at,pr.display_name,pr.description
 FROM keys k JOIN typed t ON t.id=k.id JOIN profiles pr ON pr.entity_id=k.id
), unmatched AS MATERIALIZED (
 SELECT e.id,term FROM eligible e CROSS JOIN input i CROSS JOIN unnest(i.terms) term
 WHERE e.display_name NOT ILIKE '%'||term||'%' AND COALESCE(e.description,'') NOT ILIKE '%'||term||'%'
), tag_label AS MATERIALIZED (
 SELECT l.entity_id,l.value_id FROM label l WHERE l.entity_id=ANY(ARRAY(SELECT DISTINCT u.id FROM unmatched u))
), tag_value AS MATERIALIZED (
 SELECT v.id,v.value FROM choice v WHERE v.id=ANY(ARRAY(SELECT DISTINCT value_id FROM tag_label))
 AND v.choice_set_id IN (SELECT cs.id FROM choice_set cs
  WHERE cs.attribute_type_id=(SELECT a.id FROM attribute_type a WHERE a.namespace='core' AND a.name='tags'))
), tags AS MATERIALIZED (
 SELECT l.entity_id,v.value FROM tag_label l JOIN tag_value v ON v.id=l.value_id
), blocked AS MATERIALIZED (
 SELECT DISTINCT u.id FROM unmatched u WHERE NOT EXISTS(
  SELECT FROM tags t WHERE t.entity_id=u.id AND t.value ILIKE '%'||u.term||'%')
), candidate AS MATERIALIZED (
 SELECT e.id,e.created_at FROM eligible e WHERE NOT EXISTS(SELECT FROM blocked b WHERE b.id=e.id)
), verdict AS MATERIALIZED (
 SELECT v.privilege FROM public.authz_evaluate(ARRAY(SELECT ROW(i.scope,x.privilege)::public.authz_demand
  FROM input i,unnest('{READ,READ_META}'::public.authz_privilege[]) x(privilege) WHERE i.scope IS NOT NULL),false) v(target,privilege,allowed,proofs)
 WHERE v.allowed
), ranked AS MATERIALIZED (
 SELECT row_number() OVER (ORDER BY c.created_at DESC,c.id DESC) AS pos,c.id,c.created_at FROM candidate c
), cut AS MATERIALIZED (
 -- the candidates up to the cursor, and the first span: the page from the cursor, or every candidate from the start for
 -- the total and for a list without a page
 SELECT (SELECT count(*) FROM ranked c WHERE (c.created_at,c.id)>=(i.after_at,i.after_id)) AS after,
  CASE WHEN i.total OR i.page IS NULL THEN (SELECT count(*) FROM ranked) ELSE i.page END::bigint AS size FROM input i
), chunk(k,hi,found,pos) AS (
 -- the progress row (pos NULL) carries the decided span and the readable count; the readable candidates ride beside it
 SELECT 0,CASE WHEN i.total THEN 0 ELSE x.after END,0::bigint,NULL::bigint FROM cut x,input i
 UNION ALL
 SELECT w.k+1,w.hi+(x.size<<w.k),w.found+count(d.pos) OVER (),d.pos
 FROM chunk w CROSS JOIN cut x CROSS JOIN LATERAL (
  SELECT NULL::bigint AS pos
  UNION ALL
  SELECT c.pos FROM public.authz_evaluate(ARRAY(SELECT ROW(y.id,'READ')::public.authz_demand FROM ranked y
   WHERE y.pos>w.hi AND y.pos<=w.hi+(x.size<<w.k)),false) v(target,privilege,allowed,proofs) JOIN ranked c ON c.id=v.target WHERE v.allowed) d
 WHERE w.pos IS NULL AND w.found<x.size AND w.hi<(SELECT count(*) FROM ranked)
), readable AS MATERIALIZED (
 SELECT c.id,c.created_at,c.pos FROM chunk w JOIN ranked c ON c.pos=w.pos
), ordered AS MATERIALIZED (
 SELECT r.id,r.created_at FROM readable r WHERE r.pos>(SELECT after FROM cut) ORDER BY r.pos LIMIT (SELECT i.page FROM input i)
), page AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM verdict v WHERE v.privilege='READ') AS scope_read,EXISTS(SELECT FROM verdict) AS scope_face,
  CASE WHEN (SELECT i.total FROM input i) THEN (SELECT count(*) FROM readable) ELSE 0 END AS total,
  ARRAY(SELECT r.id FROM ordered r ORDER BY r.created_at DESC,r.id DESC)::uuid[] AS ids,
  ARRAY(SELECT r.created_at FROM ordered r ORDER BY r.created_at DESC,r.id DESC)::timestamptz[] AS created
), slots AS (
 SELECT s.slot,s.stage_id,s.stage_name,r.id AS template_id
 FROM slot s LEFT JOIN readable r ON r.id=s.template_id
)
SELECT p.scope_read,p.scope_face,p.total,p.ids,p.created,s.slot,s.stage_id,s.stage_name,s.template_id
FROM page p LEFT JOIN slots s ON true;

-- name: ReadTemplateFaces :many
-- The caller passes only template ids admitted by the shared reader (Template §4.1/4.2).
WITH verdict AS MATERIALIZED (
 SELECT v.target,v.privilege FROM public.authz_evaluate(ARRAY(
  SELECT ROW(request.id,p.privilege)::public.authz_demand
  FROM unnest(sqlc.arg(ids)::uuid[]) request(id)
  CROSS JOIN unnest(enum_range(NULL::public.authz_privilege)) p(privilege)
  WHERE sqlc.arg(read_privileges)::boolean
 ),false) v(target,privilege,allowed,proofs) WHERE v.allowed
)
SELECT t.id,t.settings,
 CASE WHEN sqlc.arg(read_ready)::boolean THEN template_ready(t.id) ELSE false END::boolean AS ready,
 body.id AS body_id,CASE WHEN sqlc.arg(read_privileges)::boolean THEN
  ARRAY(SELECT v.privilege::text FROM verdict v WHERE v.target=t.id) ELSE '{}'::text[] END AS privileges
FROM template t
JOIN template_kind k ON k.kind=t.kind
LEFT JOIN entity body ON sqlc.arg(read_body)::boolean AND body.parent_id=t.id AND body.entity_type=k.body_root_type
WHERE t.id=ANY(sqlc.arg(ids)::uuid[]);

-- name: ReadStageDefaultTargets :many
-- The shared read has already admitted these stages' owner and will admit each returned template under its own READ.
SELECT stage_id,template_id FROM stage_template_default WHERE stage_id=ANY(sqlc.arg(stages)::uuid[]);
