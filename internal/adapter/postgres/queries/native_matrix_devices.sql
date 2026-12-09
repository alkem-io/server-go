-- name: NativeLiveMatrixDeviceIDs :many
SELECT a.state_key
FROM entity_actor_attribute a
JOIN attribute_type t ON t.id = a.attribute_type_id
WHERE t.namespace = 'core' AND t.name = 'matrix_device'
  AND a.entity_id = bound_actor() AND a.actor_id = bound_actor()
  AND (a.value->>'provider_subject')::uuid = sqlc.arg(provider_subject)::uuid
  AND (a.value->>'requester')::uuid = sqlc.arg(requester)::uuid
  AND a.value->>'state' = 'live'
ORDER BY a.state_key;
