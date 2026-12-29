-- name: ReadMatrixDelivery :one
SELECT value, updated_at FROM entity_actor_attribute
WHERE entity_id = bound_actor() AND actor_id = bound_actor()
  AND attribute_type_id = sqlc.arg(purpose)::uuid
  AND state_key = sqlc.arg(delivery_key)::uuid::text
  AND LEAST(to_timestamp((value->>'expires_at_unix')::double precision), updated_at + make_interval(secs =>
        CASE WHEN value ? 'expires_at_unix' THEN sqlc.arg(resume_seconds)::double precision ELSE sqlc.arg(idle_seconds)::double precision END))
        > statement_timestamp();

-- name: CreateMatrixActorState :execrows
INSERT INTO entity_actor_attribute (entity_id, actor_id, attribute_type_id, state_key, value, updated_at)
VALUES (bound_actor(), bound_actor(), sqlc.arg(kind)::uuid, sqlc.arg(key)::uuid::text,
        sqlc.arg(value)::jsonb, now())
ON CONFLICT (entity_id, actor_id, attribute_type_id, state_key) DO NOTHING;

-- name: CreateMatrixDelivery :execrows
-- A sync whose position no longer matches its connection's record gets a new record, which replaces the one the
-- position named: only that sync loop resumed from it (#411). Browser tabs share a device and keep their own.
WITH replaced AS (
    DELETE FROM entity_actor_attribute
    WHERE entity_id = bound_actor() AND actor_id = bound_actor() AND attribute_type_id = sqlc.arg(kind)::uuid
      AND state_key = sqlc.arg(replaces)::uuid::text
)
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
  AND NOT EXISTS (SELECT FROM jsonb_each(value) stored FULL JOIN jsonb_each(sqlc.arg(previous)::jsonb) read USING (key)
                  WHERE key <> 'presence' AND stored.value IS DISTINCT FROM read.value)
  AND LEAST(to_timestamp((value->>'expires_at_unix')::double precision), updated_at + make_interval(secs =>
        CASE WHEN value ? 'expires_at_unix' THEN sqlc.arg(resume_seconds)::double precision ELSE sqlc.arg(idle_seconds)::double precision END))
        > statement_timestamp();

-- name: SweepMatrixDelivery :execrows
-- A browser session's record goes at its session end or its resume window after the last write (#410); any other
-- record after the device idle time.
WITH expired AS (
    (SELECT entity_id, state_key, updated_at FROM entity_actor_attribute
     WHERE entity_id = actor_id AND attribute_type_id = sqlc.arg(purpose)::uuid
       AND (value->'expires_at_unix') IS NULL
       AND updated_at <= statement_timestamp() - make_interval(secs => sqlc.arg(idle_seconds)::double precision)
     ORDER BY updated_at LIMIT 256)
    UNION ALL
    (SELECT entity_id, state_key, updated_at FROM entity_actor_attribute
     WHERE entity_id = actor_id AND attribute_type_id = sqlc.arg(purpose)::uuid
       AND (value->'expires_at_unix') <= sqlc.arg(now_unix)::jsonb
     ORDER BY (value->'expires_at_unix'), updated_at LIMIT 256)
    UNION ALL
    (SELECT entity_id, state_key, updated_at FROM entity_actor_attribute
     WHERE attribute_type_id = sqlc.arg(purpose)::uuid
       AND updated_at <= statement_timestamp() - make_interval(secs => sqlc.arg(resume_seconds)::double precision)
       AND entity_id = actor_id AND (value->'expires_at_unix') IS NOT NULL
     ORDER BY updated_at LIMIT 256)
)
DELETE FROM entity_actor_attribute AS stored
USING expired
WHERE stored.entity_id = expired.entity_id AND stored.actor_id = expired.entity_id
  AND stored.attribute_type_id = sqlc.arg(purpose)::uuid AND stored.state_key = expired.state_key
  AND stored.updated_at = expired.updated_at;

-- name: NotifyMatrixPresence :exec
-- A waiting sync re-reads presence only when it wakes. Hint the actor's own syncs and each conversation it is a
-- member of: a peer's sync is subscribed to every conversation room it shares with the actor. The actor's room
-- credentials drive: direct and group rooms exist only under the messaging umbrella.
SELECT pg_notify('native_stream', hint.id::text)
FROM (
  SELECT bound_actor() AS id
  UNION
  SELECT r.id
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

-- name: MatrixPresenceVisible :one
-- The classic sync's peer rule for one actor: a direct or group room the caller may read that both have joined. As in
-- NativeRosterCandidates, a current ban overrides a credential and an inactive actor is no member.
WITH joined AS MATERIALIZED (
  SELECT DISTINCT own.resource_id AS id
  FROM credential own JOIN credential peer ON peer.resource_id = own.resource_id
  WHERE own.actor_id = bound_actor() AND own.resource_type = 'room' AND own.role::text IN ('member', 'admin')
    AND (own.expires_at IS NULL OR own.expires_at > now())
    AND peer.actor_id = sqlc.arg(peer)::uuid AND peer.resource_type = 'room' AND peer.role::text IN ('member', 'admin')
    AND (peer.expires_at IS NULL OR peer.expires_at > now())
    AND public.actor_active(sqlc.arg(peer)::uuid)
), states AS (
  SELECT DISTINCT ON (m.scope_id, m.state_key) m.scope_id, m.payload->>'membership' AS membership
  FROM message m
  WHERE m.scope_id = ANY(ARRAY(SELECT id FROM joined)) AND m.owner_actor_id IS NULL
    AND m.kind_id = (SELECT id FROM attribute_type WHERE namespace = 'native' AND kind = 'message' AND name = 'member')
    AND m.state_key IN (bound_actor()::text, sqlc.arg(peer)::uuid::text)
  ORDER BY m.scope_id, m.state_key, m.origin_server_ts DESC
), rooms AS MATERIALIZED (
  SELECT r.id, e.parent_id
  FROM room r JOIN entity e ON e.id = r.id
  WHERE r.id = ANY(ARRAY(SELECT id FROM joined)) AND r.kind IN ('direct', 'group')
    AND r.id NOT IN (SELECT scope_id FROM states WHERE membership = 'ban')
)
SELECT EXISTS (
  SELECT FROM public.authz_evaluate(ARRAY(
    SELECT ROW(r.id, 'READ')::public.authz_demand
    FROM rooms r JOIN entity parent ON parent.id = r.parent_id AND parent.entity_type = 'messaging'
  ), false) v
  WHERE v.allowed
)::boolean AS visible;
