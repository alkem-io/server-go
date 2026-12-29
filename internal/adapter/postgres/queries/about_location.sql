-- name: PatchProfile :one
-- A sync shows an actor's display name in the direct and group rooms where it holds a role, so a new one marks them
-- (#325).
WITH patched AS (
UPDATE profile SET
  display_name=COALESCE(sqlc.narg(display_name)::text,display_name),
  tagline=COALESCE(sqlc.narg(tagline)::text,tagline),
  description=COALESCE(sqlc.narg(description)::text,description),
  location=CASE WHEN sqlc.narg(location_patch)::jsonb IS NULL THEN location
    ELSE CASE WHEN
      COALESCE(sqlc.narg(location_patch)::jsonb->'city',location->'city','null'::jsonb) IS DISTINCT FROM COALESCE(location->'city','null'::jsonb)
      OR COALESCE(sqlc.narg(location_patch)::jsonb->'country',location->'country','null'::jsonb) IS DISTINCT FROM COALESCE(location->'country','null'::jsonb)
    THEN jsonb_build_object(
      'city',COALESCE(sqlc.narg(location_patch)::jsonb->'city',location->'city'),
      'country',COALESCE(sqlc.narg(location_patch)::jsonb->'country',location->'country')
    ) ELSE location END
  END,
  updated_at=now()
WHERE entity_id=sqlc.arg(id)::uuid
RETURNING entity_id, old.location IS DISTINCT FROM new.location AS location_changed,
  old.display_name IS DISTINCT FROM new.display_name AS name_changed
), marked AS (
UPDATE room r SET change_tx=pg_current_xact_id() FROM patched p, credential c
WHERE p.name_changed AND c.actor_id=p.entity_id AND c.resource_type='room' AND c.role::text IN ('member','admin')
  AND r.id=c.resource_id AND r.kind IN ('direct','group')
)
SELECT location_changed FROM patched;

-- name: AboutLocationToGeocode :one
SELECT p.location FROM profile p JOIN entity e ON e.id=p.entity_id
WHERE p.entity_id=$1 AND e.entity_type NOT IN ('tombstone','parked_actor') AND p.location IS NOT NULL AND NOT (p.location ?& ARRAY['lat','lng']);

-- name: GeocodeCandidates :many
SELECT p.entity_id FROM profile p JOIN entity e ON e.id=p.entity_id
WHERE p.entity_id>sqlc.arg(after_id)::uuid AND e.id>sqlc.arg(after_id)::uuid
  AND e.entity_type NOT IN ('tombstone','parked_actor') AND NOT (p.location ?& ARRAY['lat','lng'])
  AND p.location->>'country' ~ '[^[:space:]]'
ORDER BY p.entity_id LIMIT sqlc.arg(page_size)::int;

-- name: StoreAboutCoordinates :exec
UPDATE profile SET location=location || jsonb_build_object('lat',sqlc.arg(lat)::double precision,'lng',sqlc.arg(lng)::double precision),
  updated_at=now()
WHERE entity_id=sqlc.arg(id)::uuid AND location=sqlc.arg(observed_location)::jsonb;
