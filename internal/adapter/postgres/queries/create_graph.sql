-- name: InsertGraphUser :exec
SELECT create_user_graph(NULL,sqlc.arg(email)::text,sqlc.arg(first_name)::text,sqlc.arg(last_name)::text,
 sqlc.arg(display_name)::text,p_id=>sqlc.arg(id)::uuid,p_account_id=>sqlc.arg(account)::uuid,p_created_by=>sqlc.arg(author)::uuid);

-- name: AssignGraphSpacePlans :exec
SELECT assign_space_base_plans(sqlc.arg(space)::uuid,sqlc.arg(author)::uuid,sqlc.narg(plan)::uuid);

-- name: GraphSpacePlans :many
-- The account's structural space plan candidates in sort order, each with whether its quota entitlement is
-- present with capacity left.
SELECT p.plan_id::uuid AS id,(g.entitlement IS NOT NULL AND (g.quantity IS NULL OR g.usage<g.quantity))::boolean AS available
FROM space_creation_plans(ARRAY[sqlc.arg(account)::uuid],'{space}') p
CROSS JOIN LATERAL (SELECT lp.id,lp.sort_order FROM license_plan lp WHERE lp.id=p.plan_id OFFSET 0) lp
LEFT JOIN account_entitlements(ARRAY[sqlc.arg(account)::uuid]) g ON g.entitlement=p.entitlement
ORDER BY lp.sort_order,lp.id;

-- name: InsertGraphOrganization :exec
SELECT create_organization(sqlc.narg(handle)::text,sqlc.arg(display_name)::text,
 p_tagline=>sqlc.narg(tagline)::text,p_description=>sqlc.narg(description)::text,p_created_by=>sqlc.arg(author)::uuid,
 p_legal_name=>sqlc.narg(legal_name)::text,p_domain=>sqlc.narg(domain)::text,p_website=>sqlc.narg(website)::text,
 p_contact_email=>sqlc.narg(contact_email)::text,p_id=>sqlc.arg(id)::uuid,p_account_id=>sqlc.arg(account)::uuid,
 p_creator_roles=>sqlc.arg(public_create)::boolean);

-- name: InsertGraphPack :exec
SELECT create_entity_with_profile('innovation_pack',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,
 sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,
 p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
 p_detail=>jsonb_build_object('listed',sqlc.arg(listed)::boolean,'discovery_scope',sqlc.arg(discovery_scope)::public.discovery_scope));

-- name: InsertGraphContributor :exec
SELECT create_agent_graph(sqlc.arg(account)::uuid,sqlc.narg(handle)::text,sqlc.arg(display_name)::text,
 sqlc.arg(engine)::text,sqlc.arg(config)::jsonb,sqlc.arg(knowledge_source)::text,
 p_knowledge_entity_id=>sqlc.narg(knowledge_entity)::uuid,p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
 p_knowledge_base_id=>sqlc.arg(knowledge)::uuid,p_description=>sqlc.narg(description)::text,p_settings=>sqlc.arg(settings)::jsonb,
 p_knowledge_display_name=>sqlc.arg(knowledge_name)::text,p_persona_id=>sqlc.arg(persona)::uuid);

-- name: InsertGraphAttribute :execrows
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
SELECT sqlc.arg(id)::uuid,a.id,sqlc.arg(value)::jsonb,sqlc.arg(author)::uuid
FROM attribute_type a WHERE namespace='core' AND name=sqlc.arg(attribute)::text;

-- name: InsertGraphReadAssistantCapabilities :execrows
-- A new user's assistant may use every READ capability (legacy S:user.service.ts:504-510): the user's selection over
-- core.assistant_capabilities is the catalogue's READ choices, in catalogue order; an absent capability is disabled.
INSERT INTO label(entity_id,value_id,sort_order)
SELECT sqlc.arg(id)::uuid,c.id,(row_number() OVER (ORDER BY c.sort_order,c.value))::integer-1
FROM choice c
WHERE c.choice_set_id=ANY(ARRAY(
 SELECT s.id FROM choice_set s WHERE s.owner_entity_id IS NULL AND s.attribute_type_id=(
  SELECT a.id FROM attribute_type a WHERE a.namespace='core' AND a.name='assistant_capabilities' AND a.kind='choice_set')
)) AND c.settings->>'kind'='READ';

-- name: InsertGraphTemplate :exec
SELECT create_entity_with_profile('template',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,
 sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,
 p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
 p_detail=>jsonb_build_object('kind',sqlc.arg(kind)::public.authz_entity_kind,'settings',sqlc.arg(settings)::jsonb));

-- name: BindGraphTemplateDefault :execrows
INSERT INTO template_default(owner_entity_id,slot,template_id)
VALUES(sqlc.arg(owner)::uuid,sqlc.arg(slot)::text,sqlc.arg(template)::uuid)
ON CONFLICT (owner_entity_id,slot) DO UPDATE SET template_id=EXCLUDED.template_id
WHERE template_default.template_id IS NULL;

-- name: InsertGraphChoiceSet :one
INSERT INTO choice_set(owner_entity_id,attribute_type_id,name,settings)
SELECT sqlc.arg(owner)::uuid,a.id,COALESCE(a.options->>'instance_name','default'),sqlc.arg(settings)::jsonb
FROM attribute_type a WHERE namespace='core' AND name=sqlc.arg(attribute)::text
RETURNING id;

-- name: InsertGraphChoices :many
INSERT INTO choice(choice_set_id,value,description,settings,sort_order,created_by)
SELECT sqlc.arg(choice_set)::uuid,c.value,c.description,c.settings,c.sort_order,sqlc.arg(author)::uuid
FROM jsonb_to_recordset(sqlc.arg(choices)::jsonb) c(value text,description text,settings jsonb,sort_order integer)
RETURNING id,value;

-- name: GraphSpaceTemplate :one
-- The given template, else the slot on its owner (the parent's root space, the platform for a top-level space),
-- else the slot it inherits on the platform (an absent row inherits; template_id is NOT NULL); ready is the canonical gate
-- before a copy.
WITH owner AS (
 SELECT COALESCE((SELECT a.id FROM entity_ancestors(sqlc.arg(parent)::uuid) a(id,entity_type,depth)
   WHERE a.entity_type='space' ORDER BY a.depth DESC LIMIT 1),public.platform_id()) AS id
), slot AS (
 SELECT d.template_id FROM template_default d JOIN template_slot s ON s.slot=sqlc.arg(slot)::text CROSS JOIN owner o
 WHERE (d.owner_entity_id=o.id AND d.slot=s.slot) OR (d.owner_entity_id=public.platform_id() AND d.slot=COALESCE(s.inherit_slot,s.slot))
 ORDER BY (d.owner_entity_id=o.id AND d.slot=s.slot) DESC LIMIT 1
)
SELECT t.id,t.kind::text AS kind,public.template_ready(t.id) AS ready FROM template t WHERE t.id=COALESCE(sqlc.narg(template)::uuid,(SELECT template_id FROM slot));

-- name: InsertGraphSpace :exec
SELECT create_space_graph(sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,sqlc.arg(display_name)::text,sqlc.arg(facts)::jsonb,
 p_account=>sqlc.narg(account)::uuid,p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
 p_tagline=>sqlc.narg(tagline)::text,p_settings=>sqlc.arg(settings)::jsonb,p_origin_template=>sqlc.narg(origin)::uuid,p_creator_roles=>sqlc.arg(creator_roles)::boolean);

-- name: SetCreatedPostComments :exec
UPDATE entity_fact SET value=ROW('boolean',sqlc.arg(enabled)::boolean,NULL,NULL)::public.authz_scalar
WHERE entity_id=sqlc.arg(id)::uuid AND fact_id='comments_enabled';

-- name: InsertGraphBodyPost :execrows
SELECT create_entity_with_profile('post',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,
 sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,
 p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,p_detail=>sqlc.arg(detail)::jsonb)
WHERE sqlc.narg(response_limit)::bigint IS NULL OR (
 SELECT count(*) FROM (
  SELECT 1 FROM entity e JOIN post p ON p.id=e.id
  WHERE e.entity_type='post' AND e.parent_id=sqlc.arg(parent)::uuid AND e.created_by=sqlc.arg(author)::uuid
  AND (p.content_kind='form_response')=sqlc.arg(submission)::boolean
  LIMIT sqlc.narg(response_limit)::bigint
 ) existing
)<sqlc.narg(response_limit)::bigint;

-- name: GraphSpaceBodies :many
-- One source statement for the template tree and its local flow, facts, tags and post placement;
-- with a root, only that child of parent: the live space a capture copies.
WITH RECURSIVE positions(id) AS (
 SELECT e.id FROM entity e WHERE e.parent_id=sqlc.arg(parent)::uuid AND e.entity_type='space'
  AND (sqlc.narg(root)::uuid IS NULL OR e.id=sqlc.narg(root)::uuid)
 UNION ALL
 SELECT e.id FROM positions p JOIN entity e ON e.parent_id=p.id
 WHERE sqlc.arg(include_descendants)::boolean AND e.id<>p.id AND e.entity_type='space'
), kids AS MATERIALIZED (
 SELECT s.id,e.parent_id,s.sort_order,s.settings,p.display_name::text AS display_name,p.tagline,p.description,
  cs.id AS stage_set,cs.settings AS flow,current.value AS current_stage
 FROM positions position JOIN entity e ON e.id=position.id JOIN space s ON s.id=e.id JOIN profile p ON p.entity_id=e.id
 LEFT JOIN (choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage') ON cs.owner_entity_id=e.id
 LEFT JOIN choice current ON current.id=s.current_stage_id
), rows AS (
 SELECT k.id::uuid AS owner,k.parent_id::uuid AS parent,k.sort_order AS space_order,'space'::text AS carrier,k.id AS item,0::integer AS sort_order,
  k.display_name AS name,k.description,k.tagline,k.settings,k.flow,k.current_stage,
  NULL::text AS handle,NULL::boolean AS fact_boolean
 FROM kids k
 UNION ALL
 SELECT k.id,k.parent_id,k.sort_order,'tag',c.id,l.sort_order,c.value,NULL,NULL,NULL,NULL,NULL,NULL,NULL
 FROM kids k JOIN label l ON l.entity_id=k.id AND l.actor_id IS NULL JOIN choice c ON c.id=l.value_id
 JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='tags'
 WHERE sqlc.arg(include_descendants)::boolean
 UNION ALL
 SELECT k.id,k.parent_id,k.sort_order,'fact',k.id,0,f.fact_id::text,(f.value).string_value,NULL,NULL,NULL,NULL,NULL,(f.value).boolean_value
 FROM kids k JOIN entity_fact f ON f.entity_id=k.id WHERE sqlc.arg(include_descendants)::boolean
 UNION ALL
 SELECT k.id,k.parent_id,k.sort_order,'stage',c.id,c.sort_order,c.value,c.description,NULL,c.settings,NULL,NULL,NULL,NULL
 FROM kids k JOIN choice c ON c.choice_set_id=k.stage_set
 UNION ALL
 SELECT k.id,k.parent_id,k.sort_order,'post',p.id,p.sort_order,c.value,NULL,NULL,NULL,NULL,NULL,e.handle,NULL
 FROM kids k JOIN entity e ON e.parent_id=k.id JOIN post p ON p.id=e.id
 JOIN post_kind pk ON pk.kind=p.content_kind AND pk.templatable JOIN choice c ON c.id=p.stage_id
 WHERE sqlc.arg(include_posts)::boolean
)
SELECT owner,parent,space_order,carrier,item,sort_order,name,description,tagline,settings,flow,current_stage,handle,fact_boolean
FROM rows ORDER BY space_order,owner,(carrier<>'space'),carrier,sort_order,CASE WHEN carrier='tag' THEN name END,item;

-- name: LastSpacePostOrder :one
SELECT COALESCE(max(p.sort_order),-1)::integer FROM post p JOIN entity e ON e.id=p.id
WHERE e.parent_id=sqlc.arg(space)::uuid;

-- name: GraphSpaceAdmission :one
-- The gate target's type, the space type's creation rule for it
-- answered by F1 with its source privilege on the template, the parent's live state and space chain
-- (count of space ancestors, the parent included) against the ('space','space') max_depth, the effective actor's membership of
-- the parent, the hosting account's organisation and whether the parent is full.
WITH rule AS MATERIALIZED (
 SELECT r.privilege,r.source_privilege FROM entity t JOIN entity_type_config c ON c.entity_type='space'
 CROSS JOIN LATERAL unnest(c.creation_rules) AS r(kind,parent_type,context,privilege,source_privilege)
 WHERE t.id=sqlc.arg(target)::uuid AND r.parent_type=t.entity_type AND r.kind IS NULL
), answers AS MATERIALIZED (
 SELECT a.* FROM authz_evaluate(ARRAY(
   SELECT ROW(sqlc.arg(target)::uuid,r.privilege)::authz_demand FROM rule r
   UNION ALL SELECT ROW(sqlc.arg(template)::uuid,r.source_privilege)::authz_demand FROM rule r WHERE r.source_privilege IS NOT NULL),false)
  AS a(target,privilege,allowed,proofs)
)
SELECT EXISTS(SELECT FROM answers a JOIN rule r ON a.privilege=r.privilege WHERE a.target=sqlc.arg(target)::uuid AND a.allowed)::boolean AS allowed,
 EXISTS(SELECT FROM answers a JOIN rule r ON a.privilege=r.source_privilege WHERE a.target=sqlc.arg(template)::uuid AND a.allowed)::boolean AS readable,
 COALESCE((SELECT e.entity_type::text FROM entity e WHERE e.id=sqlc.arg(target)::uuid),'')::text AS target_type,
 COALESCE((SELECT e.authoring_scope_id IS NULL FROM entity e WHERE e.id=sqlc.arg(parent)::uuid),false)::boolean AS live,
 (SELECT count(*) FROM entity_ancestors(sqlc.arg(parent)::uuid) a(id,entity_type,depth) WHERE a.entity_type='space')::integer AS chain,
 (SELECT h.max_depth FROM entity_type_allowed_hierarchy h WHERE h.parent_type='space' AND h.child_type='space') AS max_depth,
 EXISTS(SELECT FROM credential c WHERE c.actor_id=sqlc.arg(actor)::uuid AND c.resource_id=sqlc.arg(parent)::uuid AND c.role::public.authz_relation='member')::boolean AS member,
 COALESCE((SELECT o.id FROM entity a JOIN entity o ON o.id=a.parent_id WHERE a.id=sqlc.narg(account)::uuid
  AND o.entity_type='organization'),'00000000-0000-0000-0000-000000000000')::uuid AS host,
 -- the parent type's declared max_children reached (checked by the caller, not a trigger)
 COALESCE((SELECT c.max_children IS NOT NULL AND (SELECT count(*) FROM entity x WHERE x.parent_id=p.id)>=c.max_children
  FROM entity p JOIN entity_type_config c ON c.entity_type=p.entity_type WHERE p.id=sqlc.arg(parent)::uuid),false)::boolean AS full;

-- name: SetGraphSpaceCopy :exec
-- The description create_space_graph leaves empty, and a child's sort_order before its siblings
-- (min(sibling, 0) - 1, or 0 for a first child); a top-level space keeps 0. The origin template's capture instant.
WITH d AS (UPDATE profile SET description=sqlc.narg(description)::text,updated_at=now() WHERE entity_id=sqlc.arg(id)::uuid AND sqlc.narg(description)::text IS NOT NULL)
UPDATE space s SET sort_order=CASE WHEN sqlc.arg(parent)::uuid=public.platform_id() THEN s.sort_order ELSE
  (SELECT CASE WHEN count(*)=0 THEN 0 ELSE LEAST(min(x.sort_order),0)-1 END FROM space x
  JOIN entity xe ON xe.id=x.id WHERE xe.parent_id=sqlc.arg(parent)::uuid AND x.id<>s.id) END,
 origin_captured_at=(SELECT t.captured_at FROM template t WHERE t.id=s.origin_template_id),updated_at=now()
WHERE s.id=sqlc.arg(id)::uuid;

-- name: GraphSourceKeys :many
-- The canonical capture's local keys: spaces, templatable posts and documents ranked by sort_order then id
-- within each parent, numbered in preorder from n1. Children are read by parent and detail rows by key, per walked
-- entity, so the read stays inside the source subtree at any table size.
WITH RECURSIVE raw AS (
 SELECT e.id,e.parent_id,e.entity_type FROM entity e WHERE e.id=sqlc.arg(source)::uuid
 UNION ALL SELECT c.id,c.parent_id,c.entity_type FROM raw w CROSS JOIN LATERAL (
  SELECT e.id,e.parent_id,e.entity_type FROM entity e WHERE e.parent_id=w.id AND e.parent_id<>e.id
   AND e.entity_type IN ('space','post','document') AND NOT (w.entity_type='post' AND e.entity_type='post') OFFSET 0) c
 WHERE c.entity_type<>'post' OR (SELECT k.templatable FROM post p JOIN post_kind k ON k.kind=p.content_kind WHERE p.id=c.id)
), ranked AS (
 SELECT x.id,x.parent_id,row_number() OVER (PARTITION BY x.parent_id ORDER BY COALESCE(CASE x.entity_type
   WHEN 'space' THEN (SELECT s.sort_order FROM space s WHERE s.id=x.id)
   WHEN 'post' THEN (SELECT p.sort_order FROM post p WHERE p.id=x.id)
   ELSE (SELECT d.sort_order FROM document d WHERE d.id=x.id) END,0),x.id) AS seq
 FROM raw x
), walk AS (
 SELECT x.id,ARRAY[0::bigint] AS path FROM ranked x WHERE x.id=sqlc.arg(source)::uuid
 UNION ALL SELECT x.id,w.path||x.seq FROM walk w JOIN ranked x ON x.parent_id=w.id
)
SELECT w.id::uuid AS id,('n'||row_number() OVER (ORDER BY w.path))::text AS key FROM walk w;

-- name: GraphSourceReferences :many
-- The copied source entities' references (an internal role is never copied) with each
-- target's type, its role's declared target_types and F1's READ verdict for the acting actor.
WITH refs AS MATERIALIZED (
 SELECT r.owner_entity_id AS owner,r.target_entity_id AS target,r.role,r.sort_order,t.entity_type::text AS target_type,
  (a.options->'target_types')::jsonb AS target_types,
  (row_number() OVER (PARTITION BY r.owner_entity_id ORDER BY r.sort_order,r.role,r.target_entity_id)-1)::integer AS position
 FROM entity_reference r JOIN entity t ON t.id=r.target_entity_id
 JOIN attribute_type a ON a.namespace='entity_reference.role' AND a.name=r.role
 WHERE r.owner_entity_id=ANY(sqlc.arg(owners)::uuid[]) AND a.options#>>'{privileges,write}' IS DISTINCT FROM 'internal'
), answers AS MATERIALIZED (
 SELECT a.* FROM authz_evaluate(ARRAY(SELECT DISTINCT ROW(r.target,'READ')::authz_demand FROM refs r),false) AS a(target,privilege,allowed,proofs)
)
SELECT r.owner::uuid AS owner,r.target::uuid AS target,r.role::text AS role,r.sort_order::integer AS sort_order,
 r.position::integer AS position,r.target_type::text AS target_type,r.target_types,
 EXISTS(SELECT FROM answers a WHERE a.target=r.target AND a.allowed)::boolean AS readable
FROM refs r ORDER BY r.owner,r.position;

-- name: InsertGraphReferences :exec
INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
SELECT r.owner,r.target,r.role,r.sort_order FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) r(owner uuid,target uuid,role text,sort_order integer);

-- name: GraphOrganizationAccount :many
-- An organisation's account and whether the actor already administers it;
-- no row when the resource is not an organisation.
SELECT a.id::uuid AS account,EXISTS(SELECT FROM credential c WHERE c.actor_id=sqlc.arg(actor)::uuid AND c.resource_id=a.id
 AND c.role::public.authz_relation='admin')::boolean AS held
FROM entity a JOIN entity o ON o.id=a.parent_id AND o.entity_type='organization'
WHERE a.parent_id=sqlc.arg(organization)::uuid AND a.entity_type='account';

-- name: MarkGraphEntity :exec
INSERT INTO entity_marker(name,entity_id) VALUES(sqlc.arg(name)::text,sqlc.arg(id)::uuid);

-- name: SetGraphCurrentStage :exec
UPDATE space SET current_stage_id=sqlc.arg(stage)::uuid,updated_at=now() WHERE id=sqlc.arg(space)::uuid;

-- name: InsertGraphRoom :exec
WITH created AS MATERIALIZED (
 SELECT create_entity_with_profile('room',sqlc.arg(parent)::uuid,sqlc.narg(handle)::text,
  sqlc.narg(display_name)::text,sqlc.narg(tagline)::text,sqlc.narg(description)::text,
  p_created_by=>sqlc.arg(author)::uuid,p_id=>sqlc.arg(id)::uuid,
  p_detail=>jsonb_build_object('kind',sqlc.arg(kind)::public.authz_entity_kind)) AS id
)
SELECT id, CASE WHEN NOT public.authoring(sqlc.arg(parent)::uuid)
 THEN pg_notify('native_stream','') END FROM created;

-- name: ReadBlueprintAsset :many
-- A digest or size comparison is visible only after admission to read the bound source.
SELECT f.content_hash,f.size FROM file f
JOIN public.file_read_set(bound_actor(),ARRAY[sqlc.arg(id)::uuid]) AS verdict(id,can_read) ON verdict.id=f.id
WHERE f.id=sqlc.arg(id)::uuid AND verdict.can_read;
