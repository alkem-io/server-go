-- name: PatchProfile :one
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
RETURNING old.location IS DISTINCT FROM new.location AS location_changed;

-- name: AboutLocationToGeocode :one
SELECT p.location FROM profile p JOIN entity e ON e.id=p.entity_id
WHERE p.entity_id=$1 AND e.entity_type NOT IN ('tombstone','parked_actor') AND p.location IS NOT NULL AND NOT (p.location ?& ARRAY['lat','lng']);

-- name: StoreAboutCoordinates :exec
UPDATE profile SET location=location || jsonb_build_object('lat',sqlc.arg(lat)::double precision,'lng',sqlc.arg(lng)::double precision),
  updated_at=now()
WHERE entity_id=sqlc.arg(id)::uuid AND location=sqlc.arg(observed_location)::jsonb;
