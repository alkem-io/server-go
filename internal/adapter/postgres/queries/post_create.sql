-- name: PostCreationState :one
WITH target AS MATERIALIZED (
 SELECT e.id,ARRAY(SELECT a.id FROM entity_ancestors(e.id) a ORDER BY a.depth)::uuid[] AS ancestors,e.entity_type,e.authoring_scope_id,root.id AS root_space,containing.id AS space_id,p.response_policy,
   p.content_kind,p.allowed_response_types,p.response_defaults,k.options AS kind_options,rule.privilege,
   COALESCE((framing.value).string_value,'')::text AS board_framing,form.options AS form_options,
   COALESCE((status.value).string_value,'')::text AS parent_status,
   COALESCE((audience.value).string_value,'')::text AS audience
 FROM entity e CROSS JOIN entity_type_config cfg
 -- the post row for the parent's type naming the child kind, else the kind-less row; the gate is
 -- on the parent, with no authoring branch.
 LEFT JOIN LATERAL (
   SELECT r.* FROM unnest(cfg.creation_rules) AS r(kind,parent_type,context,privilege,source_privilege)
   WHERE r.parent_type=e.entity_type AND (r.kind IS NULL OR r.kind=sqlc.arg(kind)::authz_entity_kind)
   ORDER BY r.kind IS NULL LIMIT 1
 ) rule ON true
 LEFT JOIN post p ON p.id=e.id LEFT JOIN post_kind k ON k.kind=p.content_kind
 LEFT JOIN entity_fact framing ON framing.entity_id=p.id AND framing.fact_id='board_framing'
 LEFT JOIN post_kind form ON form.kind='form' AND (p.content_kind='form' OR (framing.value).string_value='form')
 LEFT JOIN entity_fact status ON status.entity_id=e.id AND status.fact_id='draft_filter'
 LEFT JOIN entity_fact audience ON audience.entity_id=e.id AND audience.fact_id='response_readers'
 LEFT JOIN entity containing ON containing.id=entity_space(e.id)
 LEFT JOIN entity root ON root.id=(SELECT ancestor.id FROM entity_ancestors(e.id) ancestor
   WHERE ancestor.entity_type='space' ORDER BY ancestor.depth DESC LIMIT 1)
 WHERE e.id=sqlc.arg(parent)::uuid AND cfg.entity_type='post'
), questions AS MATERIALIZED (
 SELECT id AS target,'READ'::authz_privilege AS privilege FROM target WHERE sqlc.arg(authorize)::boolean
 UNION SELECT id,privilege FROM target WHERE sqlc.arg(authorize)::boolean AND privilege IS NOT NULL
), answers AS MATERIALIZED (
 SELECT a.* FROM authz_evaluate(ARRAY(SELECT ROW(q.target,q.privilege)::authz_demand FROM questions q),false) AS a(target,privilege,allowed,proofs)
)
SELECT e.ancestors,e.entity_type,e.authoring_scope_id,e.root_space,e.space_id,COALESCE(e.privilege::text,'')::text AS privilege,
 EXISTS(SELECT FROM answers a WHERE a.target=e.id AND a.privilege='READ'::authz_privilege AND a.allowed)::boolean AS readable,
 EXISTS(SELECT FROM answers a WHERE a.target=e.id AND a.privilege=e.privilege AND a.allowed)::boolean AS writable,
 e.response_policy,e.content_kind,e.allowed_response_types,e.response_defaults,e.kind_options,e.form_options,e.board_framing,e.parent_status,e.audience
FROM target e;

-- name: PostCreationResponseCount :one
SELECT count(*)::bigint FROM entity e JOIN post p ON p.id=e.id
WHERE e.parent_id=sqlc.arg(parent)::uuid AND e.created_by=sqlc.arg(actor)::uuid
 AND (p.content_kind='form_response')=sqlc.arg(submission)::boolean;

-- name: PostCreationKind :one
SELECT role,has_room,options FROM post_kind
WHERE kind=sqlc.arg(kind)::authz_entity_kind;

-- name: LatestPostOrder :one
SELECT COALESCE(min(p.sort_order),0)::integer AS minimum
FROM post p JOIN entity e ON e.id=p.id
WHERE e.parent_id=sqlc.arg(parent)::uuid AND p.stage_id IS NOT DISTINCT FROM sqlc.narg(stage)::uuid
 AND (p.content_kind='form_response')=sqlc.arg(submission)::boolean;

-- name: PostResponseReaderFact :exec
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
VALUES(sqlc.arg(post)::uuid,'post','response_readers',ROW('string',NULL,NULL,sqlc.arg(audience)::text)::authz_scalar)
ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;

-- name: SetPostBoardFraming :exec
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
VALUES(sqlc.arg(post)::uuid,'post','board_framing',ROW('string',NULL,NULL,sqlc.arg(framing)::text)::authz_scalar)
ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;

-- name: ClearPostResponseReaderFact :exec
DELETE FROM entity_fact WHERE entity_id=sqlc.arg(post)::uuid AND fact_id='response_readers';

-- name: CreatePostLink :execrows
INSERT INTO link(owner_entity_id,role,uri,title,description,file_id,sort_order,created_by)
SELECT sqlc.arg(owner)::uuid,a.id,sqlc.arg(uri)::text,sqlc.narg(title)::text,
 sqlc.narg(description)::text,sqlc.narg(file)::uuid,sqlc.arg(sort_order)::integer,bound_actor()
FROM attribute_type a WHERE a.id=sqlc.arg(role)::uuid AND a.kind='link_role';

-- name: PostBlueprintLinkRole :one
SELECT id FROM attribute_type WHERE namespace='core.link_role' AND name=sqlc.arg(role)::text AND kind='link_role';

-- name: PostBlueprintLabels :exec
INSERT INTO label(entity_id,value_id,sort_order)
SELECT sqlc.arg(owner)::uuid,x.id,(x.position-1)::integer
FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY x(id,position)
ON CONFLICT DO NOTHING;

-- name: SetCreatedPostLocation :exec
UPDATE profile SET location=sqlc.arg(location)::jsonb,updated_at=now() WHERE entity_id=sqlc.arg(owner)::uuid;

-- name: ReadPostTemplateBody :many
-- A template's post body, or without a template the live post a capture copies.
WITH source AS MATERIALIZED (
 SELECT t.id,t.captured_at FROM template t WHERE t.id=sqlc.narg(template)::uuid
), body AS MATERIALIZED (
 SELECT e.id FROM entity e WHERE sqlc.narg(post)::uuid IS NULL
  AND e.parent_id=(SELECT t.id FROM source t) AND e.entity_type='post'
 UNION ALL
 SELECT e.id FROM entity e WHERE e.id=sqlc.narg(post)::uuid
  AND e.authoring_scope_id IS NOT DISTINCT FROM (SELECT t.id FROM source t)
  AND ((SELECT EXISTS(SELECT 1 FROM source)) OR sqlc.narg(template)::uuid IS NULL)
)
SELECT e.id,p.content_kind,p.allowed_response_types,
 COALESCE((framing.value).string_value,'')::text AS board_framing,p.settings,p.response_policy,p.response_defaults,p.due_at,
 p.starts_at,p.ends_at,COALESCE(to_char(p.starts_on,'YYYY-MM-DD'),'')::text AS starts_on,
 COALESCE(to_char(p.ends_on,'YYYY-MM-DD'),'')::text AS ends_on,p.timezone,p.roll_up,
 pr.display_name::text AS display_name,pr.tagline,pr.description,pr.location,t.captured_at,
 COALESCE((comments.value).boolean_value,true)::boolean AS comments_enabled,
 COALESCE((audience.value).string_value,'')::text AS audience,
 EXISTS(SELECT FROM entity de WHERE de.parent_id=e.id AND de.entity_type='document')::boolean AS has_documents
FROM body e
CROSS JOIN LATERAL (SELECT p.* FROM post p WHERE p.id=e.id OFFSET 0) p
CROSS JOIN LATERAL (SELECT pr.* FROM profile pr WHERE pr.entity_id=e.id OFFSET 0) pr
LEFT JOIN source t ON true
LEFT JOIN entity_fact comments ON comments.entity_id=e.id AND comments.fact_id='comments_enabled'
LEFT JOIN entity_fact audience ON audience.entity_id=e.id AND audience.fact_id='response_readers'
LEFT JOIN entity_fact framing ON framing.entity_id=e.id AND framing.fact_id='board_framing';

-- name: ReadTemplateRows :many
-- What CopyTemplateRows copies of every owner, in one read and as stored, a row per item: clone attributes, links,
-- visual slots and gallery images and, for posts, the clone choice sets with their choices and the labels of those sets and
-- of platform vocabularies. A copy writes them by value: a template's copy reads them in its write,
-- a capture in its observation.
WITH rows AS (
 SELECT l.entity_id AS owner,'label'::text AS carrier,l.value_id AS item,NULL::uuid AS file_id,l.sort_order,NULL::text AS name,
  NULL::text AS title,NULL::text AS description,NULL::jsonb AS value,NULL::jsonb AS settings,NULL::numeric AS aspect_ratio,NULL::uuid AS id
 FROM label l JOIN choice c ON c.id=l.value_id JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id
 WHERE sqlc.arg(post)::boolean AND l.entity_id=ANY(sqlc.arg(owners)::uuid[]) AND l.actor_id IS NULL
  AND blueprint_clone(a.options) AND (cs.owner_entity_id IS NULL OR cs.owner_entity_id=platform_id()
   OR cs.owner_entity_id=l.entity_id AND a.namespace='core')
 UNION ALL
 SELECT cs.owner_entity_id,'choice',cs.id,NULL,COALESCE(c.sort_order,0),a.name,c.value,c.description,cs.settings,c.settings,NULL,c.id
 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id LEFT JOIN choice c ON c.choice_set_id=cs.id
 WHERE sqlc.arg(post)::boolean AND cs.owner_entity_id=ANY(sqlc.arg(owners)::uuid[]) AND a.namespace='core' AND blueprint_clone(a.options)
 UNION ALL
 SELECT x.entity_id,'attribute',x.attribute_type_id,NULL,0,NULL,NULL,NULL,x.value,NULL,NULL,NULL
 FROM entity_attribute x JOIN attribute_type t ON t.id=x.attribute_type_id
 WHERE x.entity_id=ANY(sqlc.arg(owners)::uuid[]) AND blueprint_clone(t.options)
 UNION ALL
 SELECT l.owner_entity_id,'link',l.role,l.file_id,l.sort_order,l.uri,l.title,l.description,NULL,NULL,NULL,l.id
 FROM link l WHERE l.owner_entity_id=ANY(sqlc.arg(owners)::uuid[])
  AND l.role<>(SELECT public.link_protocol_role('mxc_avatar')) -- setting the copied avatar creates its own locator
 UNION ALL
 SELECT p.entity_id,'visual',v.file_id,NULL,0,v.slot,v.alt,NULL,NULL,NULL,NULL,NULL
 FROM profile p CROSS JOIN LATERAL (VALUES ('avatar',p.avatar_file_id,p.avatar_alt),('banner',p.banner_file_id,p.banner_alt),
  ('banner_wide',p.banner_wide_file_id,p.banner_wide_alt),('card',p.card_file_id,p.card_alt)) v(slot,file_id,alt)
 WHERE p.entity_id=ANY(sqlc.arg(owners)::uuid[]) AND v.file_id IS NOT NULL
 UNION ALL
 SELECT g.owner_entity_id,'gallery',g.file_id,NULL,g.sort_order,g.display_name,g.alt,NULL,NULL,NULL,g.aspect_ratio,g.id
 FROM gallery_item g WHERE g.owner_entity_id=ANY(sqlc.arg(owners)::uuid[])
)
SELECT owner,carrier,item,file_id,sort_order,name,title,description,value,settings,aspect_ratio,id FROM rows
ORDER BY owner,carrier,CASE WHEN carrier='choice' THEN item END,sort_order,CASE WHEN carrier='visual' THEN name END,id;

-- name: InsertTemplateAttributes :exec
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
SELECT sqlc.arg(target)::uuid,t.type,v.value,sqlc.arg(author)::uuid
FROM unnest(sqlc.arg(types)::uuid[]) WITH ORDINALITY AS t(type,n) JOIN unnest(sqlc.arg(attribute_values)::jsonb[]) WITH ORDINALITY AS v(value,n) USING(n);

-- name: ReadTemplateLinks :many
SELECT l.role,l.uri,l.title,l.description,l.file_id,l.sort_order
FROM link l JOIN attribute_type a ON a.id=l.role
WHERE l.owner_entity_id=sqlc.arg(owner)::uuid
 AND (sqlc.narg(role_name)::text IS NULL OR (a.namespace='core.link_role' AND a.name=sqlc.narg(role_name)::text))
ORDER BY l.sort_order,l.id;

-- name: InsertTemplateCopiedLink :exec
INSERT INTO link(owner_entity_id, role, uri, title, description, file_id, sort_order, created_by)
VALUES (sqlc.arg(owner)::uuid,sqlc.arg(role)::uuid,sqlc.arg(uri)::text,sqlc.narg(title)::text,
 sqlc.narg(description)::text,sqlc.narg(file_id)::uuid,sqlc.arg(sort_order)::integer,sqlc.arg(author)::uuid);

-- name: InsertTemplateLabels :exec
INSERT INTO label(entity_id,value_id,sort_order)
SELECT sqlc.arg(target)::uuid,v.value_id,o.sort_order
FROM unnest(sqlc.arg(value_ids)::uuid[]) WITH ORDINALITY AS v(value_id,n) JOIN unnest(sqlc.arg(sort_orders)::integer[]) WITH ORDINALITY AS o(sort_order,n) USING(n)
ON CONFLICT DO NOTHING;

-- name: RecordPostTemplateUse :exec
UPDATE post SET updated_at=now(),origin_template_id=sqlc.arg(template)::uuid,origin_captured_at=sqlc.narg(captured_at)::timestamptz
WHERE id=sqlc.arg(post)::uuid;

