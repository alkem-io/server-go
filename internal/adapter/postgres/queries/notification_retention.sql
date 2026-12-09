-- name: SweepNotificationRows :exec
WITH limits AS MATERIALIZED (
    SELECT (options#>>'{notifications,retention,dead_letter_days}')::integer AS dead_letter_days,
           (options#>>'{notifications,push,inactive_cleanup_days}')::integer AS device_days
    FROM entity_type_config WHERE entity_type='platform'
), old_delivery AS (
    SELECT d.outbox_id,d.purpose,d.destination_key,d.channel
    FROM notification_delivery d CROSS JOIN limits
    WHERE (d.state='dead_letter' AND d.updated_at<transaction_timestamp()-make_interval(days=>dead_letter_days))
       OR (d.state IN ('sent','suppressed') AND NOT EXISTS (SELECT FROM outbox o WHERE o.id=d.outbox_id)
           AND (d.state<>'sent' OR d.channel<>'push'
                OR d.updated_at<=transaction_timestamp()-make_interval(days=>sqlc.arg(push_badge_days)::int))
           AND NOT EXISTS (SELECT FROM notification_delivery pending WHERE pending.outbox_id=d.outbox_id
                           AND pending.state IN ('sending','sent_unknown')))
    ORDER BY d.updated_at,d.outbox_id,d.purpose,d.destination_key,d.channel LIMIT sqlc.arg(batch_size)::int
), deliveries AS (
    DELETE FROM notification_delivery d USING old_delivery o
    WHERE (d.outbox_id,d.purpose,d.destination_key,d.channel)=(o.outbox_id,o.purpose,o.destination_key,o.channel)
      AND d.state IN ('sent','suppressed','dead_letter')
), old_device AS (
    SELECT p.id,p.status,p.last_active_at FROM push_subscription p
    JOIN attribute_type t ON t.id=p.transport_id CROSS JOIN limits
    WHERE t.options->>'class'='browser'
      AND (p.status='expired' OR (p.status='active' AND p.last_active_at<transaction_timestamp()-make_interval(days=>device_days)))
    ORDER BY p.last_active_at,p.id LIMIT sqlc.arg(batch_size)::int
), devices AS (
    DELETE FROM push_subscription p USING old_device o
    WHERE p.id=o.id AND p.status=o.status AND p.last_active_at IS NOT DISTINCT FROM o.last_active_at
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
