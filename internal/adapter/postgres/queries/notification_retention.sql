-- name: SweepNotificationRows :exec
WITH limits AS MATERIALIZED (
    SELECT (options#>>'{notifications,retention,dead_letter_days}')::integer AS dead_letter_days,
           (options#>>'{notifications,push,inactive_cleanup_days}')::integer AS device_days
    FROM entity_type_config WHERE entity_type='platform'
), old_delivery AS (
    -- Final deliveries by their own age, a batch each, oldest first (#413): dead letters after dead_letter_days, sent push
    -- rows after the iOS badge window, and the other final rows after the longest event lifetime, when no event can
    -- still be delivered. Without a loaded registry no lifetime is known, and none goes by it.
    (SELECT d.outbox_id,d.purpose,d.destination_key,d.channel FROM notification_delivery d
     WHERE d.state='dead_letter'
       AND d.updated_at<(SELECT transaction_timestamp()-make_interval(days=>dead_letter_days) FROM limits)
     ORDER BY d.updated_at LIMIT sqlc.arg(batch_size)::int)
    UNION ALL
    (SELECT d.outbox_id,d.purpose,d.destination_key,d.channel FROM notification_delivery d
     WHERE d.state='sent' AND d.channel='push'
       AND d.updated_at<=transaction_timestamp()-make_interval(days=>sqlc.arg(push_badge_days)::int)
     ORDER BY d.updated_at LIMIT sqlc.arg(batch_size)::int)
    UNION ALL
    (SELECT d.outbox_id,d.purpose,d.destination_key,d.channel FROM notification_delivery d
     WHERE (d.state='suppressed' OR (d.state='sent' AND d.channel<>'push'))
       AND d.created_at<transaction_timestamp()-make_interval(secs=>sqlc.arg(delivery_age_seconds)::float8)
       AND sqlc.arg(delivery_age_seconds)::float8>0
     ORDER BY d.created_at LIMIT sqlc.arg(batch_size)::int)
), batch AS (
    -- One row of key arrays: the planner sizes the unnested batch as small, so each key is a primary-key probe,
    -- where a join with the batch rows can scan the whole table.
    SELECT array_agg(outbox_id) AS ids,array_agg(purpose) AS purposes,array_agg(destination_key) AS keys,
           array_agg(channel) AS channels FROM old_delivery
), deliveries AS (
    DELETE FROM notification_delivery d
    USING batch b CROSS JOIN LATERAL ROWS FROM (unnest(b.ids),unnest(b.purposes),unnest(b.keys),unnest(b.channels))
        o(outbox_id,purpose,destination_key,channel)
    WHERE (d.outbox_id,d.purpose,d.destination_key,d.channel)=(o.outbox_id,o.purpose,o.destination_key,o.channel)
      AND d.state IN ('sent','suppressed','dead_letter')
), old_device AS (
    -- Browser subscriptions only, a batch per browser transport: expired ones, and active ones idle past the cleanup age.
    SELECT p.id,p.status,p.last_active_at
    FROM attribute_type t CROSS JOIN limits
    CROSS JOIN LATERAL (
        (SELECT p.id,p.status,p.last_active_at FROM push_subscription p WHERE p.transport_id=t.id AND p.status='expired'
         ORDER BY p.last_active_at LIMIT sqlc.arg(batch_size)::int)
        UNION ALL
        (SELECT p.id,p.status,p.last_active_at FROM push_subscription p WHERE p.transport_id=t.id AND p.status='active'
           AND p.last_active_at<transaction_timestamp()-make_interval(days=>limits.device_days)
         ORDER BY p.last_active_at LIMIT sqlc.arg(batch_size)::int)
    ) p
    WHERE t.namespace='push' AND t.options->>'class'='browser'
), devices AS (
    DELETE FROM push_subscription p USING old_device o
    WHERE p.id=ANY(ARRAY(SELECT id FROM old_device)) AND p.id=o.id AND p.status=o.status
      AND p.last_active_at IS NOT DISTINCT FROM o.last_active_at
), elapsed AS (
    SELECT a.entity_id,a.actor_id,a.attribute_type_id,a.state_key,a.value
    FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
    WHERE t.namespace='core' AND t.name='notification_debounce' AND a.actor_id=a.entity_id
      AND a.value->>'pending_outbox_id' IS NULL AND (a.value->>'quiet_until')::timestamptz<=statement_timestamp()
    ORDER BY a.updated_at,a.actor_id,a.state_key LIMIT sqlc.arg(batch_size)::int
)
DELETE FROM entity_actor_attribute a USING elapsed e
WHERE (a.entity_id,a.actor_id,a.attribute_type_id,a.state_key)=(e.entity_id,e.actor_id,e.attribute_type_id,e.state_key)
  AND a.value=e.value;

-- name: PruneNotificationAge :exec
-- The sweep removes rows past the inbox age, oldest first by key; intake keeps the cap (#413).
DELETE FROM notification n USING (
    SELECT created_at,id FROM notification
    WHERE created_at<transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int)
    ORDER BY created_at,id LIMIT sqlc.arg(batch_size)::int
) old
WHERE n.created_at=old.created_at AND n.id=old.id;

-- name: PruneNotificationInbox :one
WITH ranked AS (
    SELECT id,created_at,row_number() OVER (PARTITION BY recipient_id ORDER BY created_at DESC,id DESC) AS position
    FROM notification
), old_inbox AS (
    SELECT id,created_at FROM ranked
    WHERE created_at<transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int) OR position>sqlc.arg(inbox_cap)::int
    ORDER BY created_at,id LIMIT sqlc.narg(batch_size)::int
), removed AS (
    DELETE FROM notification n USING old_inbox o WHERE (n.created_at,n.id)=(o.created_at,o.id) RETURNING n.created_at
)
SELECT count(*) FILTER (WHERE created_at<transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int)) AS beyond_age,
       count(*) FILTER (WHERE created_at>=transaction_timestamp()-make_interval(days=>sqlc.arg(inbox_days)::int)) AS beyond_cap
FROM removed;
