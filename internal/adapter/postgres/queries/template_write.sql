-- name: TemplateCreateBody :one
-- Match the declared creation rule. The graph writer checks catalogue placement.
SELECT COALESCE(k.body_root_type::text,'')::text AS root_type,COALESCE(k.section_name,'')::text AS section_name,COALESCE(k.choice_set_name,'')::text AS choice_set_name,EXISTS(
 SELECT FROM authz_evaluate(ARRAY(SELECT ROW(scope.id,rule.privilege)::authz_demand WHERE rule.privilege IS NOT NULL),false) a WHERE a.allowed
)::boolean AS allowed
FROM entity scope
JOIN template_kind k ON k.kind=sqlc.arg(kind)::authz_entity_kind
JOIN entity_type_config cfg ON cfg.entity_type='template'
LEFT JOIN LATERAL (
 SELECT r.privilege
 FROM unnest(cfg.creation_rules) AS r(kind,parent_type,context,privilege,source_privilege)
 WHERE r.parent_type=scope.entity_type AND r.context IS NULL
   AND (r.kind IS NULL OR r.kind=sqlc.arg(kind)::authz_entity_kind)
 ORDER BY r.kind IS NULL LIMIT 1
) rule ON true
WHERE scope.id=sqlc.arg(scope)::uuid;

-- name: TemplateUpdateBody :one
SELECT COALESCE(k.body_root_type::text,'')::text AS root_type,COALESCE(k.section_name,'')::text AS section_name,COALESCE(k.choice_set_name,'')::text AS choice_set_name
FROM template t JOIN template_kind k ON k.kind=t.kind WHERE t.id=sqlc.arg(id)::uuid;

-- name: TemplateOwnedChoiceSet :one
SELECT cs.id,cs.settings FROM choice_set cs
JOIN attribute_type a ON a.id=cs.attribute_type_id
WHERE cs.owner_entity_id=sqlc.arg(owner)::uuid AND a.namespace='core' AND a.name=sqlc.arg(attribute)::text;

-- name: VacateTemplateChoiceValues :exec
-- Give the affected choices temporary labels until their final values are written in this transaction.
UPDATE choice SET value=chr(1)||uuidv7()::text WHERE choice_set_id=sqlc.arg(owner)::uuid AND id=ANY(sqlc.arg(ids)::uuid[]);

-- name: TemplateBodyClassification :many
SELECT c.id,p.display_name::text AS display_name,c.settings
FROM template t JOIN profile p ON p.entity_id=t.id
JOIN template_kind k ON k.kind=t.kind
JOIN attribute_type a ON a.kind='choice_set' AND a.namespace||'.'||a.name=k.choice_set_name
JOIN choice_set c ON c.attribute_type_id=a.id AND c.owner_entity_id=t.id
WHERE t.id=sqlc.arg(id)::uuid;

-- name: FindSpaceClassification :one
SELECT c.id,s.id AS owner,c.name,c.settings
FROM choice_set c JOIN space s ON s.id=c.owner_entity_id
JOIN attribute_type a ON a.id=c.attribute_type_id AND a.namespace='core' AND a.name='classification'
WHERE c.id=sqlc.arg(id)::uuid;

-- name: FindClassificationValues :many
SELECT c.id,(l.value_id IS NOT NULL)::boolean AS selected
FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
LEFT JOIN label l ON l.entity_id=cs.owner_entity_id AND l.value_id=c.id AND l.actor_id IS NULL
WHERE c.choice_set_id=sqlc.arg(id)::uuid
ORDER BY l.sort_order NULLS LAST,c.sort_order,c.id;

-- name: CopySpaceClassification :execrows
WITH target AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
 SELECT sqlc.arg(owner)::uuid,c.attribute_type_id,sqlc.arg(name)::text,sqlc.arg(settings)::jsonb
 FROM choice_set c WHERE c.id=sqlc.arg(source)::uuid RETURNING id
), choices AS (
 INSERT INTO choice(choice_set_id,value,description,settings,sort_order,created_by)
 SELECT target.id,v.value,v.description,v.settings,v.sort_order,sqlc.arg(author)::uuid
 FROM jsonb_to_recordset(sqlc.arg(choices)::jsonb) AS v(value text,description text,sort_order integer,settings jsonb)
 CROSS JOIN target
)
UPDATE entity SET updated_at=now() FROM target WHERE entity.id=sqlc.arg(owner)::uuid;

-- name: UpdateSpaceClassification :execrows
WITH changed AS (
 UPDATE choice_set SET name=sqlc.arg(name)::text,settings=sqlc.arg(settings)::jsonb
 WHERE id=sqlc.arg(id)::uuid RETURNING owner_entity_id
), removed AS (
 DELETE FROM label l USING choice c,changed x
 WHERE c.choice_set_id=sqlc.arg(id)::uuid AND l.value_id=c.id AND l.entity_id=x.owner_entity_id
  AND l.actor_id IS NULL AND NOT (l.value_id=ANY(sqlc.arg(selected)::uuid[]))
), labels AS (
 INSERT INTO label(entity_id,value_id,sort_order)
 SELECT x.owner_entity_id,c.id,v.ordering-1
 FROM changed x CROSS JOIN unnest(sqlc.arg(selected)::uuid[]) WITH ORDINALITY AS v(id,ordering)
 JOIN choice c ON c.id=v.id AND c.choice_set_id=sqlc.arg(id)::uuid
 ON CONFLICT (entity_id,value_id,COALESCE(actor_id,'00000000-0000-0000-0000-000000000000')) DO UPDATE
 SET sort_order=EXCLUDED.sort_order
)
UPDATE entity SET updated_at=now() FROM changed WHERE entity.id=changed.owner_entity_id;

-- name: RemoveSpaceClassification :execrows
WITH removed AS (
 DELETE FROM choice_set WHERE id=sqlc.arg(id)::uuid RETURNING owner_entity_id
)
UPDATE entity SET updated_at=now() FROM removed WHERE entity.id=removed.owner_entity_id;

-- name: UpdateTemplateMetadata :execrows
WITH changed AS (
 UPDATE template SET
  settings=settings||COALESCE(sqlc.narg(settings)::jsonb,'{}'::jsonb),updated_at=now()
 WHERE id=sqlc.arg(id)::uuid RETURNING id
)
UPDATE entity SET updated_at=now() FROM changed WHERE entity.id=changed.id;

-- name: GuidelineTemplateSection :one
SELECT a.namespace,a.name,v.value
FROM template t
JOIN template_kind k ON k.kind=t.kind
JOIN attribute_type a ON a.namespace||'.'||a.name=k.section_name
JOIN entity_attribute v ON v.attribute_type_id=a.id AND v.entity_id=t.id
WHERE t.id=sqlc.arg(id)::uuid AND k.kind='guidelines';

-- name: ClearTemplateSectionLinks :many
DELETE FROM link l USING attribute_type a
WHERE l.owner_entity_id=sqlc.arg(owner)::uuid AND a.id=l.role AND a.namespace='core.link_role' AND a.name=sqlc.arg(role_name)::text
RETURNING l.file_id;

-- name: TemplateCaptureGate :one
-- UPDATE on the source and the template creation rule's privilege on the
-- named scope in one evaluator call, or UPDATE on the retained template for refresh. Both check a live source;
-- the level is the captured space's (legacy input.creator.service.ts:313); the scope's bucket stages its documents.
WITH existing AS MATERIALIZED (
 SELECT t.kind FROM template t WHERE sqlc.arg(refresh)::boolean AND t.id=sqlc.arg(scope)::uuid
), create_rule AS MATERIALIZED (
 SELECT r.privilege FROM entity scope JOIN entity_type_config cfg ON cfg.entity_type='template'
 CROSS JOIN LATERAL unnest(cfg.creation_rules) AS r(kind,parent_type,context,privilege,source_privilege)
 WHERE NOT sqlc.arg(refresh)::boolean AND scope.id=sqlc.arg(scope)::uuid AND r.parent_type=scope.entity_type AND r.context IS NULL
  AND (r.kind IS NULL OR r.kind=sqlc.narg(kind)::public.authz_entity_kind)
 ORDER BY r.kind IS NULL LIMIT 1
), rule AS MATERIALIZED (
 SELECT privilege FROM create_rule
 UNION ALL SELECT 'UPDATE'::public.authz_privilege FROM existing
), origin AS MATERIALIZED (
 SELECT e.id,e.entity_type,e.parent_id,e.authoring_scope_id,t.kind,t.settings,
 CASE WHEN e.entity_type='template' AND NOT sqlc.arg(refresh)::boolean THEN 'READ' ELSE 'UPDATE' END::public.authz_privilege AS privilege
 FROM entity e LEFT JOIN template t ON t.id=e.id WHERE e.id=sqlc.arg(source)::uuid
), answers AS MATERIALIZED (
 SELECT a.target,a.privilege FROM public.authz_evaluate(ARRAY(
   SELECT ROW(origin.id,origin.privilege)::public.authz_demand FROM origin
   UNION ALL SELECT ROW(sqlc.arg(scope)::uuid,r.privilege)::public.authz_demand FROM rule r WHERE r.privilege IS NOT NULL),false)
  AS a(target,privilege,allowed,proofs) WHERE a.allowed
)
SELECT COALESCE(body.entity_type,src.entity_type)::text AS source_type,COALESCE(body.parent_id,src.parent_id)::uuid AS source_parent,
 COALESCE(body.id,src.id)::uuid AS source_body,(src.privilege='READ')::boolean AS catalogue_copy,
 CASE WHEN src.privilege='READ' THEN COALESCE(body.roots=1,false) AND template_ready(src.id) ELSE true END::boolean AS ready,
 COALESCE((SELECT t.kind::text FROM existing t),sqlc.narg(kind)::text,'')::text AS kind,
 (EXISTS(SELECT FROM answers a WHERE a.target=src.id AND a.privilege=src.privilege)
  AND EXISTS(SELECT FROM answers a JOIN rule r ON a.privilege=r.privilege WHERE a.target=sqlc.arg(scope)::uuid)
  AND (src.privilege='READ' OR (src.authoring_scope_id IS NULL
   AND EXISTS(SELECT FROM public.space_entitlements(public.entity_space(src.id)) x WHERE x.entitlement='space-flag-save-as-template'))))::boolean AS allowed,
 CASE WHEN src.privilege='READ' THEN COALESCE((src.settings->>'level')::integer,0)
 ELSE (SELECT count(*) FROM public.entity_ancestors(src.id) a(id,entity_type,depth) WHERE a.entity_type='space' AND a.depth>0)::integer END AS level,
 COALESCE(public.entity_bucket(sqlc.arg(scope)::uuid),'00000000-0000-0000-0000-000000000000'::uuid)::uuid AS bucket
FROM origin src LEFT JOIN template_kind k ON k.kind=src.kind
LEFT JOIN LATERAL (
 SELECT e.id,e.entity_type,e.parent_id,count(*) OVER() AS roots FROM entity e
 WHERE src.privilege='READ' AND e.parent_id=src.id AND e.entity_type=k.body_root_type LIMIT 1
) body ON true;

-- name: SetTemplateSource :exec
-- The captured template's source and capture instant.
UPDATE template SET source_entity_id=NULLIF(sqlc.arg(source)::uuid,'00000000-0000-0000-0000-000000000000'::uuid),
 captured_at=CASE WHEN sqlc.arg(source)::uuid<>'00000000-0000-0000-0000-000000000000'::uuid THEN now() END,
 updated_at=now() WHERE id=sqlc.arg(id)::uuid;

-- name: CaptureStructure :many
-- A capture's structure as one phase sees it, compared between the observation and the end of the write: each
-- captured space's child spaces and captured-kind posts by id, and each captured space's and post's own rows whole
-- (entity, space or post, profile), their updated_at among them. The write copies the rows it copies from the
-- observation, never re-read, so no carrier takes part; nor do documents, which keep their pinned artifacts.
WITH captured AS MATERIALIZED (SELECT x.id FROM unnest(sqlc.arg(entities)::uuid[]) AS x(id))
SELECT e.parent_id AS owner,'child'::text AS carrier,e.id::text AS item
FROM entity e LEFT JOIN post p ON p.id=e.id LEFT JOIN post_kind pk ON pk.kind=p.content_kind
WHERE e.parent_id=ANY(sqlc.arg(spaces)::uuid[]) AND e.id<>e.parent_id AND (e.entity_type='space' OR pk.templatable AND p.stage_id IS NOT NULL)
UNION ALL SELECT c.id,'entity',md5(ROW(x.*)::text) FROM captured c JOIN entity x ON x.id=c.id
UNION ALL SELECT c.id,'space',md5(ROW(x.*)::text) FROM captured c JOIN space x ON x.id=c.id
UNION ALL SELECT c.id,'post',md5(ROW(x.*)::text) FROM captured c JOIN post x ON x.id=c.id
UNION ALL SELECT c.id,'profile',md5(ROW(x.*)::text) FROM captured c JOIN profile x ON x.entity_id=c.id
ORDER BY 1,2,3;

-- name: WireArtifactSources :many
SELECT source.*, (SELECT COALESCE(entity_bucket(sqlc.arg(scope)::uuid),platform_id()))::uuid AS bucket
FROM file_read_set(bound_actor(),sqlc.arg(files)::uuid[]) AS permitted(id,can_read)
CROSS JOIN LATERAL (
 SELECT f.id,f.content_hash,f.size,f.mime,f.name,f.content_metadata
 FROM file f JOIN blob b ON b.content_hash=f.content_hash AND b.committed
 WHERE f.id=permitted.id OFFSET 0
) source WHERE permitted.can_read;
