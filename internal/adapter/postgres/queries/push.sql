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
INSERT INTO push_subscription(user_id, transport_id, endpoint, keys, user_agent, status, last_active_at, app, device_id)
VALUES (sqlc.arg('actor')::uuid, sqlc.arg('transport_id')::uuid, sqlc.arg('endpoint')::text,
        sqlc.narg('keys')::jsonb, sqlc.narg('user_agent')::text, 'active', statement_timestamp(),
        sqlc.narg('app')::text, sqlc.narg('device')::text)
ON CONFLICT(endpoint) DO UPDATE SET
    user_id = EXCLUDED.user_id,
    transport_id = EXCLUDED.transport_id,
    keys = EXCLUDED.keys,
    app = EXCLUDED.app,
    device_id = EXCLUDED.device_id,
    user_agent = COALESCE(EXCLUDED.user_agent, push_subscription.user_agent),
    status = CASE WHEN sqlc.arg('class')::text = 'browser' AND push_subscription.status = 'disabled'
                  THEN 'disabled' ELSE 'active' END,
    last_active_at = EXCLUDED.last_active_at
WHERE (SELECT old.options->>'class' FROM attribute_type old WHERE old.id = push_subscription.transport_id) = sqlc.arg('class')::text
RETURNING id, status, user_agent, app;

-- name: ListPushSubscriptions :many
-- A registration bound to a device whose grant is no longer live is never sent to (NotificationPushTargets), so it is
-- not listed either. The caller's live devices are read once.
WITH live_devices AS MATERIALIZED (
    SELECT a.state_key FROM entity_actor_attribute a
    WHERE a.entity_id = $1 AND a.actor_id = $1 AND a.value->>'state' = 'live'
      AND a.attribute_type_id = (SELECT id FROM attribute_type WHERE namespace = 'core' AND name = 'matrix_device')
)
SELECT p.id, substr(t.name, length('transport.') + 1)::text AS transport, p.status, p.user_agent, p.app
FROM push_subscription p JOIN attribute_type t ON t.id = p.transport_id
WHERE p.user_id = $1 AND (p.device_id IS NULL OR p.device_id IN (SELECT state_key FROM live_devices))
  AND t.options->>'class' <> 'pusher' -- a Matrix pusher is listed by GET /pushers only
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
-- A device-bound caller deletes only a registration still bound to its own device: another session may have registered
-- the same endpoint since, and the compare runs on the row the delete finds (#270).
DELETE FROM push_subscription WHERE id = sqlc.arg('id')::uuid AND user_id = sqlc.arg('actor')::uuid
  AND (sqlc.narg('device')::text IS NULL OR device_id = sqlc.narg('device')::text) RETURNING id;

-- name: DeleteDevicePushSubscriptions :exec
DELETE FROM push_subscription WHERE user_id = sqlc.arg('actor')::uuid AND device_id = sqlc.arg('device')::text;

-- name: TrimPushSubscriptions :exec
-- The person keeps their newest eligible devices of the class up to the cap, the incoming one first. A registration bound
-- to a device that logged out is no eligible device, so it holds no slot (#270). The caller's live devices are read once.
WITH live_devices AS MATERIALIZED (
    SELECT a.state_key FROM entity_actor_attribute a
    WHERE a.entity_id = sqlc.arg('actor')::uuid AND a.actor_id = sqlc.arg('actor')::uuid AND a.value->>'state' = 'live'
      AND a.attribute_type_id = (SELECT id FROM attribute_type WHERE namespace = 'core' AND name = 'matrix_device')
)
DELETE FROM push_subscription p WHERE p.id IN (
    SELECT device.id FROM push_subscription device JOIN attribute_type t ON t.id = device.transport_id
    WHERE device.user_id = sqlc.arg('actor')::uuid AND t.options->>'class' = sqlc.arg('class')::text
      AND (sqlc.arg('class')::text <> 'browser' OR device.status = 'active')
    ORDER BY (device.device_id IS NULL OR device.device_id IN (SELECT state_key FROM live_devices)) DESC,
             device.id = sqlc.arg('keep')::uuid DESC,
             CASE WHEN sqlc.arg('class')::text = 'native' THEN device.last_active_at END DESC NULLS LAST,
             device.created_at DESC, device.id DESC
    OFFSET sqlc.arg('cap')::int
);

-- name: NotificationPushTargets :many
-- live is false for a registration bound to a device whose grant is not live: a subscribePush that committed after its
-- device's logout. The sender treats it as gone, so it is deleted without a send. The recipient's live devices are read once.
WITH live_devices AS MATERIALIZED (
    SELECT a.state_key FROM entity_actor_attribute a
    WHERE a.entity_id=$1::uuid AND a.actor_id=$1::uuid AND a.value->>'state'='live'
      AND a.attribute_type_id=(SELECT id FROM attribute_type WHERE namespace='core' AND name='matrix_device')
)
SELECT d.id,d.transport_id,(t.options->>'adapter')::text AS adapter,(t.options->>'class')::text AS class,d.endpoint,d.keys,d.app,
       d.device_id,(d.device_id IS NULL OR d.device_id IN (SELECT state_key FROM live_devices))::boolean AS live
FROM push_subscription d JOIN attribute_type t ON t.id=d.transport_id
WHERE d.user_id=$1::uuid AND d.status='active';

-- name: RecordNotificationPush :exec
-- Feedback applies to the registration as the send read it, its owner, binding, app and keys: one registered again
-- meanwhile (by another actor, on another device, for another app, or with new keys) stays as it is. Each write target
-- carries the whole check, so a row changed after the statement's snapshot is checked again as it is now.
WITH retired AS (
    DELETE FROM push_subscription d
    WHERE d.id=sqlc.arg(id)::uuid AND NOT sqlc.arg(browser)::boolean AND d.user_id=sqlc.arg(actor)::uuid
      AND d.transport_id=sqlc.arg(transport_id)::uuid AND d.device_id IS NOT DISTINCT FROM sqlc.narg(device_id)::text
      AND d.app IS NOT DISTINCT FROM sqlc.narg(app)::text AND COALESCE(d.keys,'null'::jsonb)=COALESCE(sqlc.narg(keys)::jsonb,'null'::jsonb)
)
UPDATE push_subscription d
SET status=CASE WHEN sqlc.arg(gone)::boolean THEN 'expired' ELSE d.status END,
    last_active_at=CASE WHEN sqlc.arg(gone)::boolean THEN d.last_active_at ELSE statement_timestamp() END
WHERE d.id=sqlc.arg(id)::uuid AND sqlc.arg(browser)::boolean AND d.status='active' AND d.user_id=sqlc.arg(actor)::uuid
  AND d.transport_id=sqlc.arg(transport_id)::uuid AND d.device_id IS NOT DISTINCT FROM sqlc.narg(device_id)::text
  AND d.app IS NOT DISTINCT FROM sqlc.narg(app)::text AND COALESCE(d.keys,'null'::jsonb)=COALESCE(sqlc.narg(keys)::jsonb,'null'::jsonb);

-- name: ListMatrixPushers :many
-- The caller's Matrix pushers on its live devices (GET /pushers); the caller's live devices are read once.
WITH live_devices AS MATERIALIZED (
    SELECT a.state_key FROM entity_actor_attribute a
    WHERE a.entity_id = sqlc.arg('actor')::uuid AND a.actor_id = sqlc.arg('actor')::uuid AND a.value->>'state' = 'live'
      AND a.attribute_type_id = (SELECT id FROM attribute_type WHERE namespace = 'core' AND name = 'matrix_device')
)
SELECT p.keys
FROM push_subscription p JOIN attribute_type t ON t.id = p.transport_id
WHERE p.user_id = sqlc.arg('actor')::uuid AND t.options->>'class' = 'pusher'
  AND (p.device_id IS NULL OR p.device_id IN (SELECT state_key FROM live_devices))
ORDER BY p.created_at, p.id;

-- name: DeleteMatrixPusher :exec
-- POST /pushers/set with kind null: the caller's pusher of that app id and pushkey, by its registration endpoint, ends;
-- none to end is no error (Matrix client-server API).
DELETE FROM push_subscription p USING attribute_type t
WHERE p.endpoint = sqlc.arg('endpoint')::text AND p.user_id = sqlc.arg('actor')::uuid
  AND t.id = p.transport_id AND t.options->>'class' = 'pusher';

-- name: DeleteOtherMatrixPushers :exec
-- POST /pushers/set without append: the pushers other people hold for the same app id and pushkey end (Matrix
-- client-server API), found by the pusher index.
DELETE FROM push_subscription p USING attribute_type t
WHERE p.app = sqlc.arg('app')::text AND p.keys ? 'pushkey' AND p.keys->>'pushkey' = sqlc.arg('pushkey')::text
  AND p.user_id <> sqlc.arg('actor')::uuid AND t.id = p.transport_id AND t.options->>'class' = 'pusher';

-- name: ActorsWithPushDevices :many
-- The recipients with an active push registration the send would use, of any class or, pushers_only, a Matrix pusher:
-- only they get a chat event's push, and only a pusher's owner a read receipt's counts. A registration bound to a device
-- whose grant is no longer live is none (NotificationPushTargets). Each recipient's registrations are read by its key.
SELECT requested.id::uuid AS user_id
FROM (SELECT DISTINCT unnest(sqlc.arg('actors')::uuid[]) AS id) requested
CROSS JOIN LATERAL (
    SELECT FROM push_subscription p JOIN attribute_type t ON t.id = p.transport_id
    WHERE p.user_id = requested.id AND p.status = 'active'
      AND (t.options->>'class' = 'pusher' OR NOT sqlc.arg('pushers_only')::boolean)
      AND (p.device_id IS NULL OR EXISTS (
        SELECT FROM entity_actor_attribute a
        WHERE a.entity_id = requested.id AND a.actor_id = requested.id AND a.state_key = p.device_id
          AND a.attribute_type_id = (SELECT id FROM attribute_type WHERE namespace = 'core' AND name = 'matrix_device')
          AND a.value->>'state' = 'live'))
    LIMIT 1
) device;
