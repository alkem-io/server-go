-- name: SearchSpineRows :many
-- Resolve shared ancestors once. Go follows the returned parent pointers for each candidate.
WITH RECURSIVE spine AS (
 SELECT e.id, e.parent_id, e.entity_type, (e.authoring_scope_id IS NOT NULL) AS authoring
 FROM unnest(sqlc.arg(ids)::uuid[]) i(id)
 CROSS JOIN LATERAL (SELECT * FROM entity e WHERE e.id=i.id OFFSET 0) e
 UNION
 SELECT p.id, p.parent_id, p.entity_type, (p.authoring_scope_id IS NOT NULL)
 FROM spine s
 CROSS JOIN LATERAL (SELECT * FROM entity p WHERE p.id=s.parent_id AND p.id<>s.id OFFSET 0) p
), tag_labels AS MATERIALIZED (
 SELECT l.entity_id,l.value_id,l.sort_order
 FROM unnest(sqlc.arg(ids)::uuid[]) i(id)
 CROSS JOIN LATERAL (SELECT l.* FROM label l
  WHERE sqlc.arg(include_documents)::boolean AND l.entity_id=i.id AND l.actor_id IS NULL OFFSET 0) l
), tag_values AS MATERIALIZED (
 SELECT c.id,c.value,c.choice_set_id FROM choice c
 WHERE c.id=ANY(ARRAY(SELECT DISTINCT l.value_id FROM tag_labels l))
), tag_sets AS MATERIALIZED (
 SELECT s.id,s.attribute_type_id FROM choice_set s
 WHERE s.id=ANY(ARRAY(SELECT DISTINCT v.choice_set_id FROM tag_values v))
), tags AS (
 SELECT l.entity_id, array_agg(c.value ORDER BY l.sort_order, c.value)::text[] AS values
 FROM tag_labels l JOIN tag_values c ON c.id=l.value_id
 JOIN tag_sets cs ON cs.id=c.choice_set_id
 WHERE cs.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='tags')
 GROUP BY l.entity_id
), services AS (
 SELECT DISTINCT a.entity_id FROM unnest(sqlc.arg(ids)::uuid[]) i(id)
 CROSS JOIN LATERAL (SELECT a.entity_id FROM entity_attribute a
  WHERE sqlc.arg(include_documents)::boolean AND a.entity_id=i.id AND a.value='true'::jsonb
  AND a.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='service_profile') OFFSET 0) a
)
SELECT s.id, s.parent_id, s.entity_type::text AS entity_type, s.authoring::boolean AS authoring,
 COALESCE(p.display_name, '')::text AS display_name, p.tagline, p.description, p.location,
 COALESCE(po.content_kind::text,'')::text AS content_kind, po.stage_id,
 COALESCE(d.doc_type::text,'')::text AS doc_type, COALESCE(d.role,'')::text AS doc_role,
 d.content_file_id, f.content_hash, COALESCE(f.size,0)::bigint AS content_size,
 COALESCE(f.mime,'')::text AS content_mime,
 COALESCE(purpose.value->>'why','')::text AS why, COALESCE(purpose.value->>'who','')::text AS who,
 (services.entity_id IS NOT NULL)::boolean AS service_profile,
 COALESCE(tags.values, '{}'::text[])::text[] AS tags,
 COALESCE(t.kind::text,'')::text AS template_kind
FROM spine s
LEFT JOIN LATERAL (SELECT p.* FROM profile p WHERE p.entity_id=s.id AND s.id=ANY(sqlc.arg(ids)::uuid[])
 AND sqlc.arg(include_documents)::boolean OFFSET 0) p ON true
LEFT JOIN LATERAL (SELECT p.content_kind, p.stage_id FROM post p
 WHERE p.id=s.id AND s.entity_type='post' AND sqlc.arg(include_documents)::boolean OFFSET 0) po ON true
LEFT JOIN LATERAL (SELECT d.doc_type, d.role, d.content_file_id FROM document d WHERE d.id=s.id AND s.entity_type='document'
 AND sqlc.arg(include_documents)::boolean OFFSET 0) d ON true
LEFT JOIN LATERAL (SELECT f.content_hash, f.size, f.mime FROM file f WHERE f.id=d.content_file_id OFFSET 0) f ON true
LEFT JOIN LATERAL (
 SELECT a.value FROM entity_attribute a
 WHERE s.entity_type='space' AND sqlc.arg(include_documents)::boolean
 AND s.id=ANY(sqlc.arg(ids)::uuid[]) AND a.entity_id=s.id
 AND a.attribute_type_id=(SELECT t.id FROM attribute_type t WHERE t.namespace='core' AND t.name='purpose') OFFSET 0
) purpose ON true
LEFT JOIN LATERAL (SELECT t.kind FROM template t WHERE t.id=s.id AND s.entity_type='template'
 AND sqlc.arg(include_documents)::boolean AND s.id=ANY(sqlc.arg(ids)::uuid[]) OFFSET 0) t ON true
LEFT JOIN tags ON tags.entity_id=s.id
LEFT JOIN services ON services.entity_id=s.id;

-- name: SearchDescendantIDs :many
WITH RECURSIVE down(id, entity_type) AS (
 SELECT e.id, e.entity_type FROM unnest(sqlc.arg(ids)::uuid[]) i(id)
 CROSS JOIN LATERAL (SELECT id, entity_type FROM entity WHERE id=i.id OFFSET 0) e
 UNION
 SELECT e.id, e.entity_type FROM down d
 CROSS JOIN LATERAL (SELECT id, entity_type FROM entity WHERE parent_id=d.id AND id<>parent_id OFFSET 0) e
)
SELECT id FROM down
WHERE id<>ALL(sqlc.arg(ids)::uuid[]) AND entity_type=ANY(sqlc.arg(types)::text[]::public.authz_entity_type[])
ORDER BY id;

-- name: SearchEntityIDsAfter :many
SELECT e.id FROM entity e
WHERE e.entity_type=ANY(sqlc.arg(types)::text[]::public.authz_entity_type[]) AND e.id>sqlc.arg(after)::uuid
ORDER BY e.id LIMIT sqlc.arg(page)::int;

-- name: SearchCategoryRows :many
-- The platform's seeded search categories with their settings as stored (settings.type_set is decoded in Go).
SELECT c.value, c.settings FROM choice c
JOIN choice_set s ON s.id=c.choice_set_id AND COALESCE(s.owner_entity_id,'00000000-0000-0000-0000-000000000000'::uuid)=public.platform_id()
JOIN attribute_type t ON t.id=s.attribute_type_id AND t.namespace='core' AND t.name='search_categories'
ORDER BY c.sort_order, c.value;

-- name: SearchTypeRows :many
-- Per entity type its search listing exclusions, as stored.
SELECT c.entity_type::text AS entity_type, ('search'=ANY(c.listing_exclusions))::boolean AS excluded,
 ('search'=ANY(c.service_profile_listing_exclusions))::boolean AS service_profile_excluded
FROM entity_type_config c;

-- name: SearchHierarchyRows :many
-- The complete hierarchy catalogue at startup; Go derives which types can live under a space.
SELECT h.parent_type::text AS parent_type, h.child_type::text AS child_type
FROM entity_type_allowed_hierarchy h;

-- name: SearchStageOwner :many
-- The entity owning the choice set a core/stage choice belongs to; no row when the id is no stage.
SELECT s.owner_entity_id FROM choice_set s
WHERE s.id=(SELECT c.choice_set_id FROM choice c WHERE c.id=sqlc.arg(stage)::uuid)
 AND EXISTS(SELECT FROM attribute_type t WHERE t.id=s.attribute_type_id AND t.namespace='core' AND t.name='stage');

-- name: SearchScopeMembers :many
-- The given actors holding the scope's declared entry role.
SELECT DISTINCT cr.actor_id FROM credential cr
WHERE cr.resource_id=sqlc.arg(scope)::uuid AND cr.actor_id=ANY(sqlc.arg(actors)::uuid[])
 AND (cr.expires_at IS NULL OR cr.expires_at>transaction_timestamp())
 AND cr.role::text=(SELECT t.membership_entry_role::text FROM entity_type_config t
  WHERE t.entity_type=(SELECT e.entity_type FROM entity e WHERE e.id=sqlc.arg(scope)::uuid));

-- name: SearchFileDocuments :many
-- Office/PDF publishes in the File transaction. Yjs publishes only on the committed Collaboration save.
SELECT id FROM document
WHERE content_file_id = sqlc.arg(file)::uuid AND role = 'content' AND doc_type NOT IN ('richtext', 'excalidraw')
ORDER BY id;

-- name: SearchTemplateCandidates :many
-- Resolve ranked template keys and their current listed packs. A scoped pack is returned even without a match.
WITH requested AS MATERIALIZED (
 SELECT e.id, e.parent_id AS pack_id, t.kind, r.rank
 FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY r(id,rank)
 CROSS JOIN LATERAL (
  SELECT id, parent_id FROM entity WHERE id=r.id AND entity_type='template'
   AND (sqlc.narg(pack_id)::uuid IS NULL OR parent_id=sqlc.narg(pack_id)::uuid) OFFSET 0
 ) e
 CROSS JOIN LATERAL (
  SELECT kind FROM template WHERE id=e.id AND kind=ANY(sqlc.arg(kinds)::text[]::authz_entity_kind[])
   AND (kind<>'document' OR EXISTS (
    SELECT FROM entity child JOIN document body ON body.id=child.id
    WHERE child.parent_id=e.id AND child.entity_type='document' AND body.doc_type='excalidraw'
   )) OFFSET 0
 ) t
), pack_ids AS (
 SELECT requested.pack_id FROM requested
 UNION SELECT sqlc.narg(pack_id)::uuid WHERE sqlc.narg(pack_id)::uuid IS NOT NULL
)
SELECT p.id AS pack_id, COALESCE(r.id,p.id)::uuid AS node_id, COALESCE(r.kind::text,'')::text AS kind
FROM pack_ids i
CROSS JOIN LATERAL (SELECT id FROM innovation_pack WHERE id=i.pack_id AND listed OFFSET 0) p
LEFT JOIN requested r ON r.pack_id=p.id
ORDER BY r.rank;
