-- name: PatchPlatformSettings :execrows
UPDATE entity_attribute
SET value=value || sqlc.arg(patch)::jsonb, updated_at=now(), updated_by=sqlc.arg(author)::uuid
WHERE entity_id=platform_id() AND attribute_type_id=sqlc.arg(setting)::uuid;

-- name: SetWellKnownVirtualContributor :many
WITH written AS (
  INSERT INTO entity_marker(name,entity_id)
  SELECT sqlc.arg(marker)::text,e.id FROM entity e
  WHERE e.id=sqlc.arg(contributor)::uuid AND e.entity_type='virtual_contributor'
  ON CONFLICT(name) DO UPDATE SET entity_id=EXCLUDED.entity_id
  RETURNING name,entity_id
)
SELECT name,entity_id FROM written
UNION ALL
SELECT name,entity_id FROM entity_marker
WHERE name=ANY(sqlc.arg(markers)::text[]) AND name<>sqlc.arg(marker)::text
  AND EXISTS (SELECT FROM written)
ORDER BY name;
