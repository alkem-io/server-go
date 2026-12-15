-- Profile queries (reset). Visuals are the profile's slot files.
-- name: GetProfileByEntityID :one
SELECT entity_id, display_name::text AS display_name, tagline, description, location, updated_at
FROM profile WHERE entity_id = $1;
