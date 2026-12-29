-- core/matrix_device: one self-keyed actor-state row per (effective actor, device) holding that device's single
-- immutable grant family (model 735ea04e). The declared lifecycle guard is the authority over every change; these
-- writes only select the exact family.

-- name: MatrixDeviceGrant :one
SELECT a.value
FROM entity_actor_attribute a
JOIN attribute_type t ON t.id = a.attribute_type_id
WHERE t.namespace = 'core' AND t.name = 'matrix_device'
  AND a.entity_id = sqlc.arg(effective_id)::uuid AND a.actor_id = sqlc.arg(effective_id)::uuid
  AND a.state_key = sqlc.arg(device_id)::text;

-- name: ClaimingMatrixDeviceGrants :many
SELECT a.entity_id, a.state_key, a.value
FROM entity_actor_attribute a
JOIN attribute_type t ON t.id = a.attribute_type_id
WHERE t.namespace = 'core' AND t.name = 'matrix_device'
  AND a.entity_id = a.actor_id
  AND a.value->>'state' = 'claiming'
  AND (a.value->>'provider_subject')::uuid = sqlc.arg(provider_subject)::uuid
  AND a.value->>'client_id' = sqlc.arg(client_id)::text
ORDER BY a.entity_id, a.state_key;

-- name: ClaimMatrixDeviceGrant :one
-- Inserts the claiming row; a row already holding exactly this family (family, client, requester, provider subject)
-- retains its value (identity update), and any other row returns nothing.
INSERT INTO entity_actor_attribute (entity_id, actor_id, attribute_type_id, state_key, value, updated_at)
SELECT sqlc.arg(effective_id)::uuid, sqlc.arg(effective_id)::uuid, t.id, sqlc.arg(device_id)::text, sqlc.arg(value)::jsonb, now()
FROM attribute_type t
WHERE t.namespace = 'core' AND t.name = 'matrix_device'
ON CONFLICT (entity_id, actor_id, attribute_type_id, state_key) DO UPDATE SET value = entity_actor_attribute.value, updated_at = now()
WHERE (entity_actor_attribute.value->>'consent_request_id')::uuid = (EXCLUDED.value->>'consent_request_id')::uuid
  AND entity_actor_attribute.value->>'client_id' = EXCLUDED.value->>'client_id'
  AND (entity_actor_attribute.value->>'requester')::uuid = (EXCLUDED.value->>'requester')::uuid
  AND (entity_actor_attribute.value->>'provider_subject')::uuid = (EXCLUDED.value->>'provider_subject')::uuid
RETURNING (value->>'state')::text AS state;

-- name: SetMatrixDeviceGrantState :execrows
-- Updates only an actual transition so concurrent retries cannot both append an audit.
-- The lifecycle guard refuses any undeclared transition. The state patch is {"state": state}.
UPDATE entity_actor_attribute a
SET value = a.value || sqlc.arg(state_patch)::jsonb, updated_at = now()
FROM attribute_type t
WHERE t.id = a.attribute_type_id AND t.namespace = 'core' AND t.name = 'matrix_device'
  AND a.entity_id = sqlc.arg(effective_id)::uuid AND a.actor_id = sqlc.arg(effective_id)::uuid
  AND a.state_key = sqlc.arg(device_id)::text
  AND (a.value->>'consent_request_id')::uuid = sqlc.arg(consent_request_id)::uuid
  AND a.value->>'client_id' = sqlc.arg(client_id)::text
  AND a.value->>'state' IS DISTINCT FROM sqlc.arg(state)::text;
