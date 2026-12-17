-- name: ReadMatrixDelivery :one
SELECT value, updated_at FROM entity_actor_attribute
WHERE entity_id = bound_actor() AND actor_id = bound_actor()
  AND attribute_type_id = sqlc.arg(purpose)::uuid
  AND state_key = sqlc.arg(delivery_key)::uuid::text
  AND COALESCE(to_timestamp((value->>'expires_at_unix')::double precision),
        updated_at + make_interval(secs => sqlc.arg(idle_seconds)::double precision)) > statement_timestamp();

-- name: CreateMatrixActorState :execrows
INSERT INTO entity_actor_attribute (entity_id, actor_id, attribute_type_id, state_key, value, updated_at)
VALUES (bound_actor(), bound_actor(), sqlc.arg(kind)::uuid, sqlc.arg(key)::uuid::text,
        sqlc.arg(value)::jsonb, now())
ON CONFLICT (entity_id, actor_id, attribute_type_id, state_key) DO NOTHING;

-- name: UpdateMatrixDelivery :execrows
-- The compare-and-set guards what a sync delivered, not the presence mode: a sync's set_presence and a presence
-- PUT on the same device both write that mode, and the later writer wins without superseding the other request.
UPDATE entity_actor_attribute
SET value = COALESCE(sqlc.narg(value)::jsonb, value), updated_at = now()
WHERE entity_id = bound_actor() AND actor_id = bound_actor()
  AND attribute_type_id = sqlc.arg(purpose)::uuid
  AND state_key = sqlc.arg(delivery_key)::uuid::text
  AND value - 'presence' = sqlc.arg(previous)::jsonb - 'presence'
  AND COALESCE(to_timestamp((value->>'expires_at_unix')::double precision),
        updated_at + make_interval(secs => sqlc.arg(idle_seconds)::double precision)) > statement_timestamp();

-- name: SweepMatrixDelivery :execrows
WITH expired AS (
    (SELECT entity_id, state_key, updated_at FROM entity_actor_attribute
     WHERE entity_id = actor_id AND attribute_type_id = sqlc.arg(purpose)::uuid
       AND (value->'expires_at_unix') IS NULL
       AND updated_at <= statement_timestamp() - make_interval(secs => sqlc.arg(idle_seconds)::double precision)
     ORDER BY updated_at LIMIT 256)
    UNION ALL
    (SELECT entity_id, state_key, updated_at FROM entity_actor_attribute
     WHERE entity_id = actor_id AND attribute_type_id = sqlc.arg(purpose)::uuid
       AND (value->'expires_at_unix') <= to_jsonb(floor(extract(epoch FROM statement_timestamp()))::bigint)
     ORDER BY (value->'expires_at_unix'), updated_at LIMIT 256)
)
DELETE FROM entity_actor_attribute AS stored
USING expired
WHERE stored.entity_id = expired.entity_id AND stored.actor_id = expired.entity_id
  AND stored.attribute_type_id = sqlc.arg(purpose)::uuid AND stored.state_key = expired.state_key
  AND stored.updated_at = expired.updated_at;

-- name: NotifyMatrixPresence :exec
-- A waiting sync re-reads presence only when it wakes. Hint the actor's own syncs and each conversation it is a
-- member of: a peer's sync is subscribed to every conversation room it shares with the actor. The actor's own syncs
-- read everything again, since its chat_presence preference is account data.
SELECT pg_notify('native_stream', hint.id)
FROM (
  SELECT 'access:'||bound_actor()::text AS id
  UNION
  SELECT r.id::text
  FROM credential c
  CROSS JOIN LATERAL (SELECT r.id FROM room r WHERE r.id = c.resource_id AND r.kind IN ('direct', 'group') OFFSET 0) r
  WHERE c.actor_id = bound_actor() AND c.resource_type = 'room'
    AND c.role::text IN ('member', 'admin')
    AND (c.expires_at IS NULL OR c.expires_at > now())
) hint;

-- name: NativeMatrixPeerPresence :many
WITH recent AS MATERIALIZED (
    SELECT a.actor_id, a.value, a.updated_at
    FROM entity_actor_attribute a
    JOIN attribute_type t ON t.id = a.attribute_type_id
    WHERE a.actor_id = ANY(sqlc.arg(actors)::uuid[]) AND a.entity_id = a.actor_id
      AND t.namespace = 'native' AND t.kind = 'actor_state' AND t.name = 'sync_delivery'
      AND a.updated_at > statement_timestamp() - make_interval(secs => sqlc.arg(activity_seconds)::double precision)
)
SELECT r.actor_id, 'sync_delivery'::text AS name, COALESCE(r.value->>'presence','')::text AS value, r.updated_at
FROM recent r
WHERE r.value ? 'presence' AND COALESCE(to_timestamp((r.value->>'expires_at_unix')::double precision),
      r.updated_at + make_interval(secs => sqlc.arg(idle_seconds)::double precision)) > statement_timestamp()
UNION ALL
SELECT a.actor_id, t.name, COALESCE(a.value->>'show_online', a.value->>'status_msg', '')::text AS value, a.updated_at
FROM entity_actor_attribute a
JOIN attribute_type t ON t.id = a.attribute_type_id
WHERE a.actor_id = ANY(sqlc.arg(actors)::uuid[]) AND a.entity_id = a.actor_id AND a.state_key = ''
  AND t.namespace = 'native' AND t.kind = 'actor_state' AND t.name IN ('chat_presence', 'presence_status');

-- name: ReadMatrixPresenceDeliveries :many
WITH recent AS MATERIALIZED (
    SELECT state_key, value, updated_at
    FROM entity_actor_attribute
    WHERE entity_id = bound_actor() AND actor_id = bound_actor() AND attribute_type_id = sqlc.arg(purpose)::uuid
      AND updated_at > statement_timestamp() - make_interval(secs => sqlc.arg(activity_seconds)::double precision)
)
SELECT state_key::uuid AS delivery_key, value FROM recent
WHERE value->>'device' = sqlc.arg(device)::text
  AND COALESCE(to_timestamp((value->>'expires_at_unix')::double precision),
      updated_at + make_interval(secs => sqlc.arg(idle_seconds)::double precision)) > statement_timestamp()
ORDER BY state_key;
