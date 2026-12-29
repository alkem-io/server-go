-- name: NativeCallRoomStates :many
SELECT DISTINCT ON (m.scope_id, m.state_key) m.scope_id, m.id, m.sender_id, m.state_key, m.origin_server_ts, m.payload
FROM attribute_type t JOIN message m ON m.kind_id=t.id
WHERE t.namespace='native' AND t.kind='message' AND t.name='call_member'
  AND m.scope_id=ANY(sqlc.arg(rooms)::uuid[]) AND m.owner_actor_id IS NULL AND m.state_key IS NOT NULL AND m.sender_id IS NOT NULL
ORDER BY m.scope_id,m.state_key,m.origin_server_ts DESC;

-- name: ReadNativeCallLeave :one
SELECT value FROM entity_actor_attribute
WHERE entity_id=bound_actor() AND actor_id=bound_actor()
  AND attribute_type_id=sqlc.arg(kind)::uuid AND state_key=sqlc.arg(key)::uuid::text;

-- name: ConsumeNativeCallLeave :execrows
DELETE FROM entity_actor_attribute
WHERE entity_id=bound_actor() AND actor_id=bound_actor()
  AND attribute_type_id=sqlc.arg(kind)::uuid AND state_key=sqlc.arg(key)::uuid::text
  AND value=sqlc.arg(previous)::jsonb;

-- name: DueNativeCallLeaves :many
SELECT actor_id, attribute_type_id, state_key::uuid AS delay_id, value
FROM entity_actor_attribute
WHERE entity_id=actor_id AND attribute_type_id=(
  SELECT id FROM attribute_type WHERE namespace='native' AND kind='actor_state' AND name=sqlc.arg(kind_name)::text
)
  AND (value->'expires_at_unix')<=to_jsonb(floor(extract(epoch FROM statement_timestamp()))::bigint)
ORDER BY (value->'expires_at_unix'),updated_at LIMIT 256;
