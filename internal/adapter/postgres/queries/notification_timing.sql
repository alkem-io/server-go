-- name: NotificationWindows :many
-- Each requested debounce window's stored value, absent as NULL, and the statement time the new windows start at.
SELECT k.recipient::uuid AS recipient,t.id AS kind,k.state_key::text AS state_key,a.value,statement_timestamp()::timestamptz AS now
FROM ROWS FROM(unnest(sqlc.arg(recipients)::uuid[]),unnest(sqlc.arg(state_keys)::text[])) k(recipient,state_key)
CROSS JOIN attribute_type t
LEFT JOIN entity_actor_attribute a ON (a.entity_id,a.actor_id,a.attribute_type_id,a.state_key)=(k.recipient,k.recipient,t.id,k.state_key)
WHERE t.namespace='core' AND t.name='notification_debounce' AND t.kind='actor_state'
ORDER BY k.recipient,k.state_key;

-- name: WriteNotificationWindows :many
-- A window absent at the read is inserted; a stored one is replaced only over the value read. A window is its recipient
-- and state key, and finds its values by its position among the windows.
WITH inserted AS (
    INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
    SELECT i.recipient,i.recipient,sqlc.arg(kind)::uuid,i.state_key,i.next
    FROM ROWS FROM(unnest(sqlc.arg(recipients)::uuid[]),unnest(sqlc.arg(state_keys)::text[]),unnest(sqlc.arg(observed)::jsonb[]),
      unnest(sqlc.arg(next)::jsonb[])) i(recipient,state_key,observed,next)
    WHERE i.observed IS NULL
    ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO NOTHING
    RETURNING actor_id,state_key
), replaced AS (
    UPDATE entity_actor_attribute a
    SET value=(sqlc.arg(next)::jsonb[])[array_position(sqlc.arg(windows)::text[],a.entity_id::text||' '||a.state_key)],updated_at=now()
    WHERE a.entity_id=ANY(sqlc.arg(recipients)::uuid[]) AND a.actor_id=ANY(sqlc.arg(recipients)::uuid[])
      AND a.attribute_type_id=sqlc.arg(kind)::uuid AND a.state_key=ANY(sqlc.arg(state_keys)::text[]) AND a.actor_id=a.entity_id
      AND a.value=(sqlc.arg(observed)::jsonb[])[array_position(sqlc.arg(windows)::text[],a.entity_id::text||' '||a.state_key)]
    RETURNING a.actor_id,a.state_key
)
SELECT actor_id,state_key FROM inserted UNION ALL SELECT actor_id,state_key FROM replaced;

-- name: TakeDueNotificationDigest :one
WITH due AS (
    SELECT a.entity_id,a.actor_id,a.attribute_type_id,a.state_key,a.value
    FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
    WHERE t.namespace='core' AND t.name='notification_debounce' AND a.actor_id=a.entity_id
      AND a.value->>'pending_outbox_id' IS NOT NULL
      AND (a.value->>'quiet_until')::timestamptz<=statement_timestamp()
    ORDER BY (a.value->>'quiet_until')::timestamptz,a.actor_id,a.state_key LIMIT 1
), taken AS (
    DELETE FROM entity_actor_attribute a USING due d
    WHERE (a.entity_id,a.actor_id,a.attribute_type_id,a.state_key)=(d.entity_id,d.actor_id,d.attribute_type_id,d.state_key)
      AND a.value=d.value
    RETURNING a.actor_id,a.state_key,a.value
)
SELECT d.actor_id,d.state_key,(d.value->>'first_pending_at')::timestamptz AS window_start,
       o.id AS outbox_id,o.kind,o.aggregate_id,o.payload,o.created_at,u.email
FROM taken d JOIN outbox o ON o.id=(d.value->>'pending_outbox_id')::bigint
LEFT JOIN "user" u ON u.id=d.actor_id
WHERE NOT EXISTS (SELECT FROM parked_actor p WHERE p.id=d.actor_id);
