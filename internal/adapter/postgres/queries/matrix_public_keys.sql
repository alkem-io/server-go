-- name: NativeMatrixDevicePublicKeys :many
SELECT keys.entity_id, keys.state_key, keys.value
FROM entity_actor_attribute keys
JOIN attribute_type key_type ON key_type.id = keys.attribute_type_id
JOIN attribute_type grant_type ON grant_type.namespace = 'core' AND grant_type.name = 'matrix_device'
JOIN entity_actor_attribute grant_row ON grant_row.entity_id = keys.entity_id AND grant_row.actor_id = keys.actor_id
  AND grant_row.attribute_type_id = grant_type.id AND grant_row.state_key = keys.state_key
WHERE key_type.namespace = 'native' AND key_type.name = 'matrix_public_keys'
  AND keys.entity_id = ANY(sqlc.arg(actors)::uuid[]) AND keys.entity_id = keys.actor_id
  AND grant_row.value->>'state' = 'live';

-- name: SetNativeMatrixDevicePublicKey :execrows
INSERT INTO entity_actor_attribute (entity_id, actor_id, attribute_type_id, state_key, value, updated_at)
SELECT bound_actor(), bound_actor(), t.id, sqlc.arg(device)::text, sqlc.arg(value)::jsonb, now()
FROM attribute_type t
WHERE t.namespace = 'native' AND t.name = 'matrix_public_keys' AND t.kind = 'actor_state'
ON CONFLICT (entity_id, actor_id, attribute_type_id, state_key)
DO UPDATE SET value = EXCLUDED.value, updated_at = now();

-- name: DeleteNativeMatrixDevicePublicKey :exec
DELETE FROM entity_actor_attribute a USING attribute_type t
WHERE a.attribute_type_id = t.id AND t.namespace = 'native' AND t.name = 'matrix_public_keys'
  AND a.entity_id = sqlc.arg(actor)::uuid AND a.actor_id = sqlc.arg(actor)::uuid AND a.state_key = sqlc.arg(device)::text;
