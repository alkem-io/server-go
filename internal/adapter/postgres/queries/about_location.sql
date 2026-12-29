-- name: PatchProfile :one
UPDATE profile SET
  display_name=COALESCE(sqlc.narg(display_name)::text,display_name),
  tagline=COALESCE(sqlc.narg(tagline)::text,tagline),
  description=COALESCE(sqlc.narg(description)::text,description),
  location=COALESCE(sqlc.narg(location)::jsonb,location),
  updated_at=now()
WHERE entity_id=sqlc.arg(id)::uuid
  AND (sqlc.narg(location)::jsonb IS NULL OR location IS NOT DISTINCT FROM sqlc.narg(observed_location)::jsonb)
RETURNING old.location IS DISTINCT FROM new.location AS location_changed;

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
UPDATE profile SET location=location || sqlc.arg(coordinates)::jsonb,updated_at=now()
WHERE entity_id=sqlc.arg(id)::uuid AND location=sqlc.arg(observed_location)::jsonb;

-- name: ProfileLocation :one
SELECT location FROM profile WHERE entity_id=sqlc.arg(id)::uuid;
