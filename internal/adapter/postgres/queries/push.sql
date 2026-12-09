-- name: NotificationPushAdapters :many
SELECT (options->>'adapter')::text AS adapter
FROM attribute_type WHERE namespace='push' AND kind='setting' AND name LIKE 'transport.%';

-- name: FindPushTransport :one
SELECT t.id, (t.options->>'class')::text AS class,
       COALESCE((c.options#>>'{notifications,push,max_subscriptions_per_user}')::int, 0)::int AS device_cap
FROM attribute_type t
JOIN entity_type_config c ON c.entity_type = 'platform'
WHERE t.namespace = 'push' AND t.kind = 'setting' AND t.name = 'transport.' || sqlc.arg('transport')::text;

-- name: UpsertPushSubscription :one
INSERT INTO push_subscription(user_id, transport_id, endpoint, keys, user_agent, status, last_active_at)
VALUES (sqlc.arg('actor')::uuid, sqlc.arg('transport_id')::uuid, sqlc.arg('endpoint')::text,
        sqlc.narg('keys')::jsonb, sqlc.narg('user_agent')::text, 'active', statement_timestamp())
ON CONFLICT(endpoint) DO UPDATE SET
    user_id = EXCLUDED.user_id,
    transport_id = EXCLUDED.transport_id,
    keys = EXCLUDED.keys,
    user_agent = COALESCE(EXCLUDED.user_agent, push_subscription.user_agent),
    status = CASE WHEN sqlc.arg('class')::text = 'browser' AND push_subscription.status = 'disabled'
                  THEN 'disabled' ELSE 'active' END,
    last_active_at = EXCLUDED.last_active_at
WHERE (SELECT old.options->>'class' FROM attribute_type old WHERE old.id = push_subscription.transport_id) = sqlc.arg('class')::text
RETURNING id, status, user_agent;

-- name: ListPushSubscriptions :many
SELECT p.id, substr(t.name, length('transport.') + 1)::text AS transport, p.status, p.user_agent
FROM push_subscription p JOIN attribute_type t ON t.id = p.transport_id
WHERE p.user_id = $1
ORDER BY p.created_at DESC, p.id DESC;

-- name: OwnedPushSubscription :one
SELECT (t.options->>'class')::text AS class, p.status,
       COALESCE((c.options#>>'{notifications,push,max_subscriptions_per_user}')::int, 0)::int AS device_cap
FROM push_subscription p
JOIN attribute_type t ON t.id = p.transport_id
JOIN entity_type_config c ON c.entity_type = 'platform'
WHERE p.id = sqlc.arg('id')::uuid AND p.user_id = sqlc.arg('actor')::uuid;

-- name: SetPushSubscriptionStatus :one
UPDATE push_subscription SET status = sqlc.arg('status')::text
WHERE id = sqlc.arg('id')::uuid AND user_id = sqlc.arg('actor')::uuid RETURNING id;

-- name: DeletePushSubscription :one
DELETE FROM push_subscription WHERE id = sqlc.arg('id')::uuid AND user_id = sqlc.arg('actor')::uuid RETURNING id;

-- name: TrimPushSubscriptions :exec
DELETE FROM push_subscription p WHERE p.id IN (
    SELECT device.id FROM push_subscription device JOIN attribute_type t ON t.id = device.transport_id
    WHERE device.user_id = sqlc.arg('actor')::uuid AND device.id <> sqlc.arg('keep')::uuid
      AND t.options->>'class' = sqlc.arg('class')::text
      AND (sqlc.arg('class')::text <> 'browser' OR device.status = 'active')
    ORDER BY CASE WHEN sqlc.arg('class')::text = 'native' THEN device.last_active_at END DESC NULLS LAST,
             device.created_at DESC, device.id DESC
    OFFSET sqlc.arg('other_devices')::int
);

-- name: NotificationPushTargets :many
SELECT d.id,d.transport_id,(t.options->>'adapter')::text AS adapter,(t.options->>'class')::text AS class,d.endpoint,d.keys
FROM push_subscription d JOIN attribute_type t ON t.id=d.transport_id
WHERE d.user_id=$1::uuid AND d.status='active';

-- name: RecordNotificationPush :exec
WITH feedback AS (
    SELECT (v->>'id')::uuid AS id, (v->>'transport_id')::uuid AS transport_id,
           (v->>'browser')::boolean AS browser, (v->>'gone')::boolean AS gone
    FROM jsonb_array_elements(sqlc.arg(feedback)::jsonb) v
), retired AS (
    DELETE FROM push_subscription d USING feedback f
    WHERE d.id=f.id AND d.user_id=sqlc.arg(actor)::uuid AND d.transport_id=f.transport_id AND NOT f.browser
)
UPDATE push_subscription d
SET status=CASE WHEN f.gone THEN 'expired' ELSE d.status END,
    last_active_at=CASE WHEN f.gone THEN d.last_active_at ELSE statement_timestamp() END
FROM feedback f
WHERE d.id=f.id AND d.user_id=sqlc.arg(actor)::uuid AND d.transport_id=f.transport_id
  AND f.browser AND d.status='active';
