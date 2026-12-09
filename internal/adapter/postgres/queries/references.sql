-- name: ReferenceRole :one
-- An entity_reference.role row as seen from the owner (no row when the owner is unknown; declared false for an unknown role).
SELECT (a.id IS NOT NULL)::boolean AS declared,COALESCE(public.attribute_applies(a,e.entity_type,NULL),false)::boolean AS applicable,
 COALESCE(a.options#>>'{privileges,write}','UPDATE')::text AS write_privilege,
 ARRAY(SELECT jsonb_array_elements_text(COALESCE(CASE WHEN c.options#>'{curated,roles}' ? sqlc.arg(role)::text THEN c.options#>'{curated,target_types}' END,a.options->'target_types','[]'::jsonb)))::text[] AS target_types,
 COALESCE(a.options->'cardinality','{}'::jsonb)::jsonb AS cardinality,
 COALESCE(c.options#>'{curated,roles}' ? sqlc.arg(role)::text,false)::boolean AS curated
FROM entity e LEFT JOIN attribute_type a ON a.namespace='entity_reference.role' AND a.name=sqlc.arg(role)::text
LEFT JOIN entity_type_config c ON c.entity_type=e.entity_type
WHERE e.id=sqlc.arg(owner)::uuid;

-- name: ReferenceTargetTypes :many
SELECT e.id,e.entity_type::text AS entity_type,
 (e.entity_type<>'space' OR e.parent_id=public.platform_id())::boolean AS top_level
FROM entity e WHERE e.id=ANY(sqlc.arg(ids)::uuid[]);

-- name: OwnerReferenceTargets :many
SELECT r.target_entity_id
FROM entity_reference r
WHERE r.owner_entity_id=sqlc.arg(owner)::uuid AND r.role=sqlc.arg(role)::text
ORDER BY r.sort_order,r.target_entity_id;

-- name: ReplaceOwnerReferences :exec
WITH desired AS (
 SELECT id,(position-1)::integer AS sort_order
 FROM unnest(sqlc.arg(targets)::uuid[]) WITH ORDINALITY AS item(id,position)
), gone AS (
 DELETE FROM entity_reference r WHERE r.owner_entity_id=sqlc.arg(owner)::uuid AND r.role=sqlc.arg(role)::text
 AND NOT EXISTS (SELECT FROM desired d WHERE d.id=r.target_entity_id)
), written AS (
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
 SELECT sqlc.arg(owner)::uuid,d.id,sqlc.arg(role)::text,d.sort_order FROM desired d
 ON CONFLICT (owner_entity_id,role,target_entity_id) DO UPDATE SET sort_order=EXCLUDED.sort_order
 WHERE entity_reference.sort_order<>EXCLUDED.sort_order
)
UPDATE entity SET updated_at=now() WHERE id=sqlc.arg(owner)::uuid;

-- name: SetSpaceAudience :execrows
-- The API audience maps to the space's one parent rights policy fact.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
SELECT s.id,'space','parent_rights_policy',ROW('string',NULL,NULL,sqlc.arg(parent_rights_policy)::text)::public.authz_scalar FROM space s WHERE s.id=sqlc.arg(id)::uuid
ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;
