-- name: ReadTemplates :many
-- One round of the library's, a scope's or a scope's defaults' templates: the scope's own READ and READ_META, then the
-- templates newest first after the (created_at, id) cursor, each parent's read from the cursor in
-- idx_entity_library_child_created and stopped at the span (#237; no span: a list without a page or a total, every
-- template), each candidate's READ deciding these rows only; the page's values come from the shared reader by id. No scope
-- is the public library: the templates of listed packs whose discovery scope is public; each term in the display name, the
-- description or a tag (legacy library.service.ts:233-262,326-352 at 77fb57b60); an account scope, its packs' templates
-- (the create dialog's account source); any other scope its own templates; defaults, the templates the scope's slots and
-- stages name.
WITH input AS MATERIALIZED (
 SELECT sqlc.narg(scope)::uuid AS scope,sqlc.narg(kinds)::text[]::public.authz_entity_kind[] AS kinds,sqlc.arg(terms)::text[] AS terms,
  sqlc.arg(defaults)::boolean AS defaults,COALESCE(a.entity_type='account',false) AS account,a.parent_id AS host
 FROM (SELECT sqlc.narg(scope)::uuid AS id) s LEFT JOIN LATERAL (
  SELECT e.entity_type,e.parent_id FROM entity e WHERE e.id=s.id OFFSET 0
 ) a ON true
), verdict AS MATERIALIZED (
 SELECT v.privilege FROM public.authz_evaluate(ARRAY(SELECT ROW(i.scope,x.privilege)::public.authz_demand
  FROM input i,unnest('{READ,READ_META}'::public.authz_privilege[]) x(privilege) WHERE i.scope IS NOT NULL),false) v(target,privilege,allowed,proofs)
 WHERE v.allowed
), admitted AS MATERIALIZED (
 -- a scope the caller may not READ lists nothing: its templates and slots are never read, so none leaves the statement
 SELECT i.scope IS NULL OR EXISTS(SELECT FROM verdict v WHERE v.privilege='READ') AS read FROM input i
), account_host AS MATERIALIZED (
 SELECT i.scope,i.host=bound_actor() OR EXISTS(
  SELECT FROM credential c WHERE c.actor_id=bound_actor() AND c.resource_id=i.host AND c.resource_type='organization'
   AND c.role::public.authz_relation IN ('associate','admin','owner') AND (c.expires_at IS NULL OR c.expires_at>now())) AS associated
 FROM input i WHERE i.account AND NOT i.defaults
), slot AS MATERIALIZED (
 -- slot defaults are template_default rows; a stage's default is its stage_template_default row
 SELECT d.slot::text AS slot,NULL::uuid AS stage_id,NULL::text AS stage_name,d.template_id
 FROM input i JOIN template_default d ON d.owner_entity_id=i.scope WHERE i.defaults AND (SELECT a.read FROM admitted a)
 UNION ALL
 SELECT 'stage',sd.stage_id,v.value,sd.template_id FROM input i JOIN choice_set cs ON cs.owner_entity_id=i.scope
  JOIN choice v ON v.choice_set_id=cs.id JOIN stage_template_default sd ON sd.stage_id=v.id WHERE i.defaults AND (SELECT a.read FROM admitted a)
), pack_keys AS MATERIALIZED (
 SELECT e.id,a.associated FROM account_host a JOIN entity e ON e.parent_id=a.scope AND e.entity_type='innovation_pack'
 UNION ALL
 SELECT e.id,false FROM input i JOIN entity e ON e.entity_type='innovation_pack' WHERE i.scope IS NULL
), packs AS MATERIALIZED (
 SELECT p.id,p.listed,p.discovery_scope FROM innovation_pack p WHERE p.id=ANY(ARRAY(SELECT id FROM pack_keys))
), parent AS MATERIALIZED (
 SELECT i.scope AS id FROM input i WHERE i.scope IS NOT NULL AND NOT i.account AND NOT i.defaults AND (SELECT a.read FROM admitted a)
 UNION ALL
 SELECT p.id FROM input i CROSS JOIN pack_keys k JOIN packs p ON p.id=k.id
 WHERE (SELECT a.read FROM admitted a) AND (p.discovery_scope='public' AND (i.scope IS NOT NULL OR p.listed)
    OR p.discovery_scope='own_organization' AND k.associated)
), source AS MATERIALIZED (
 SELECT k.id,k.created_at FROM parent p CROSS JOIN LATERAL (
  SELECT e.id,e.created_at FROM entity e WHERE e.parent_id=p.id AND e.entity_type='template' AND e.id<>e.parent_id
   AND (e.created_at,e.id)<(COALESCE(sqlc.narg(after_at)::timestamptz,'infinity'),COALESCE(sqlc.narg(after_id)::uuid,'ffffffff-ffff-ffff-ffff-ffffffffffff'))
  ORDER BY e.created_at DESC,e.id DESC LIMIT sqlc.narg(span)::integer) k
 UNION ALL
 SELECT e.id,e.created_at FROM entity e WHERE e.id=ANY(ARRAY(SELECT template_id FROM slot))
 ORDER BY created_at DESC,id DESC LIMIT sqlc.narg(span)::integer
), typed AS MATERIALIZED (
 SELECT t.id FROM template t CROSS JOIN input i
 WHERE t.id=ANY(ARRAY(SELECT id FROM source)) AND (i.kinds IS NULL OR t.kind=ANY(i.kinds))
), eligible AS MATERIALIZED (
 SELECT s.id,pr.display_name,pr.description FROM source s JOIN typed t ON t.id=s.id JOIN profile pr ON pr.entity_id=s.id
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
), readable AS MATERIALIZED (
 SELECT v.target::uuid AS id FROM public.authz_evaluate(ARRAY(SELECT ROW(e.id,'READ')::public.authz_demand FROM eligible e
  WHERE NOT EXISTS(SELECT FROM blocked b WHERE b.id=e.id)),false) v(target,privilege,allowed,proofs) WHERE v.allowed
), page AS MATERIALIZED (
 SELECT EXISTS(SELECT FROM verdict v WHERE v.privilege='READ') AS scope_read,EXISTS(SELECT FROM verdict) AS scope_face,
  (SELECT count(*) FROM readable)::integer AS readable,
  ARRAY(SELECT s.id FROM source s ORDER BY s.created_at DESC,s.id DESC)::uuid[] AS ids,
  ARRAY(SELECT s.created_at FROM source s ORDER BY s.created_at DESC,s.id DESC)::timestamptz[] AS created,
  ARRAY(SELECT r.id IS NOT NULL FROM source s LEFT JOIN readable r ON r.id=s.id ORDER BY s.created_at DESC,s.id DESC)::boolean[] AS listed
), slots AS (
 SELECT s.slot,s.stage_id,s.stage_name,r.id AS template_id
 FROM slot s LEFT JOIN readable r ON r.id=s.template_id
)
SELECT p.scope_read,p.scope_face,p.readable,p.ids,p.created,p.listed,s.slot,s.stage_id,s.stage_name,s.template_id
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
