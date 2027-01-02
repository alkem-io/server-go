-- name: RecoverNotificationDeliveries :exec
WITH stale AS (
    SELECT d.outbox_id,d.purpose,d.destination_key,d.channel,d.attempts,
           d.created_at<=statement_timestamp()-make_interval(secs=>sqlc.arg(max_age_seconds)::int) AS expired
    FROM notification_delivery d
    WHERE d.state IN ('sending','sent_unknown') AND (
        d.created_at<=statement_timestamp()-make_interval(secs=>sqlc.arg(max_age_seconds)::int)
        OR (d.state='sending' AND d.attempts>0 AND d.outcome IS NULL
            AND d.updated_at<=statement_timestamp()-make_interval(secs=>sqlc.arg(reclaim_seconds)::int))
    )
    ORDER BY d.updated_at,d.outbox_id,d.purpose,d.destination_key,d.channel
    LIMIT sqlc.arg(batch_size)::int
)
UPDATE notification_delivery d SET state=CASE WHEN s.expired THEN 'dead_letter' ELSE 'sent_unknown' END,
    outcome=CASE WHEN s.expired THEN 'expired' ELSE 'outcome_unknown' END,
    destination=CASE WHEN s.expired THEN NULL ELSE d.destination END,
    payload=CASE WHEN s.expired THEN NULL ELSE d.payload END, updated_at=now()
FROM stale s
WHERE (d.outbox_id,d.purpose,d.destination_key,d.channel)=(s.outbox_id,s.purpose,s.destination_key,s.channel)
  AND d.attempts=s.attempts AND d.state IN ('sending','sent_unknown')
  AND (s.expired OR (d.state='sending' AND d.outcome IS NULL));

-- name: ClaimNotificationDelivery :one
WITH candidate AS (
    SELECT d.outbox_id,d.purpose,d.destination_key,d.channel,d.attempts,d.state,
      COALESCE((SELECT CASE WHEN bool_or(r.id=(o.payload->>'sender_id')) THEN 'sender_erased'
                           WHEN count(*)>0 THEN 'source_or_actor_erased' END
                FROM (SELECT value AS id FROM jsonb_array_elements_text(d.payload#>'{refs,actors}')
                      UNION SELECT value FROM jsonb_array_elements_text(o.payload#>'{refs,actors}')) r
                WHERE NOT EXISTS (SELECT FROM entity e WHERE e.id=r.id::uuid)
                   OR EXISTS (SELECT FROM parked_actor p WHERE p.id=r.id::uuid)),
        CASE WHEN o.id IS NULL OR (d.recipient_id IS NOT NULL AND NOT public.actor_active(d.recipient_id))
             THEN 'source_or_actor_erased' END)::text AS suppression
    FROM notification_delivery d LEFT JOIN outbox o ON o.id=d.outbox_id
    WHERE (d.state='sent_unknown' OR (d.state='sending' AND (d.attempts=0 OR d.outcome='provider_failed')))
      AND d.attempts<sqlc.arg(max_attempts)::smallint
      AND d.created_at>statement_timestamp()-make_interval(secs=>sqlc.arg(max_age_seconds)::int)
    ORDER BY d.updated_at,d.outbox_id,d.purpose,d.destination_key,d.channel LIMIT 1
)
UPDATE notification_delivery d SET state=CASE WHEN c.suppression IS NOT NULL THEN 'suppressed' ELSE 'sending' END,
    attempts=CASE WHEN c.suppression IS NOT NULL THEN d.attempts ELSE d.attempts+1 END,
    outcome=c.suppression,
    destination=CASE WHEN c.suppression IS NOT NULL THEN NULL ELSE d.destination END,
    payload=CASE WHEN c.suppression IS NOT NULL THEN NULL ELSE d.payload END, updated_at=now()
FROM candidate c
WHERE (d.outbox_id,d.purpose,d.destination_key,d.channel)=(c.outbox_id,c.purpose,c.destination_key,c.channel)
  AND (d.attempts,d.state)=(c.attempts,c.state)
RETURNING d.outbox_id,d.purpose,d.destination_key,d.recipient_id,d.channel,d.attempts,d.state,d.destination,d.payload;

-- name: FinishNotificationDelivery :exec
-- An e-mail is exhausted by its claims (the table's check reads all 5); a push by its endpoints' calls, on any claim.
UPDATE notification_delivery SET state=sqlc.arg(new_state)::text, outcome=sqlc.narg(outcome)::text,
    attempts=CASE WHEN sqlc.narg(outcome)::text='exhausted' AND channel<>'push' THEN 5 ELSE attempts END,
    destination=CASE WHEN sqlc.arg(new_state)::text IN ('sent','suppressed','dead_letter') THEN NULL ELSE destination END,
    payload=CASE WHEN sqlc.arg(new_state)::text IN ('sent','suppressed','dead_letter') THEN NULL ELSE payload END,
    updated_at=now()
WHERE outbox_id=sqlc.arg(outbox_id)::bigint AND purpose=sqlc.arg(purpose)::text
  AND destination_key=sqlc.arg(destination_key)::text AND channel=sqlc.arg(channel)::text
  AND state='sending' AND attempts=sqlc.arg(attempts)::smallint;

-- name: UpdatePushEndpointProgress :execrows
-- One endpoint's calls of a claimed push, kept in the row's destination under the registration's id and changed in
-- place by that key: the claim that owns the row writes it, each time from the value it last wrote, so a sibling
-- endpoint's write stays and a stale claim writes nothing.
UPDATE notification_delivery
SET destination=jsonb_set(COALESCE(destination,'{}'::jsonb),ARRAY[sqlc.arg(endpoint)::uuid::text],sqlc.arg(progress)::jsonb),
    updated_at=now()
WHERE outbox_id=sqlc.arg(outbox_id)::bigint AND purpose=sqlc.arg(purpose)::text
  AND destination_key=sqlc.arg(destination_key)::text AND channel='push'
  AND state='sending' AND attempts=sqlc.arg(attempts)::smallint
  AND destination->(sqlc.arg(endpoint)::uuid::text) IS NOT DISTINCT FROM sqlc.narg(previous)::jsonb;

-- name: ResetPushBadgeCount :execrows
INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value,updated_at)
SELECT e.id,e.id,t.id,'','null'::jsonb,now()
FROM entity e JOIN attribute_type t
  ON t.namespace='core' AND t.name='notification_badge_opened' AND t.kind='actor_state'
WHERE e.id=bound_actor() AND attribute_applies(t,e.entity_type,NULL)
ON CONFLICT (entity_id,actor_id,attribute_type_id,state_key)
DO UPDATE SET updated_at = now();

-- name: NotificationPushBadge :one
-- A read receipt's counts-only push (outcome counts_only) raised no alert, so it adds nothing.
SELECT (count(*)+1)::bigint FROM notification_delivery d
WHERE d.recipient_id=sqlc.arg(recipient)::uuid AND d.channel='push' AND d.state='sent' AND d.outcome IS NULL
  AND d.updated_at>GREATEST(statement_timestamp()-make_interval(days=>sqlc.arg(window_days)::int),(
      SELECT a.updated_at FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
      WHERE a.actor_id=sqlc.arg(recipient)::uuid AND a.entity_id=a.actor_id AND a.state_key=''
        AND t.namespace='core' AND t.name='notification_badge_opened' AND t.kind='actor_state'
  ));

-- name: CoveredMentionPushes :many
-- Of the messages a group chat's push digest is about to count, those a mention push reached the recipient with at once
-- (S29-GROUP-MENTION-APP-PUSH): the push digest leaves them out, so nobody is told twice, until the mention is older than
-- the window. A mention push still pending or of unknown outcome covers its message too; a suppressed one or one that
-- definitely failed does not, so the digest tells of the message. The recipient's deliveries are read by their key.
SELECT DISTINCT (o.payload->>'message_id')::uuid AS message_id
FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
WHERE d.recipient_id=sqlc.arg(recipient)::uuid AND d.purpose='mention' AND d.channel='push'
  AND d.created_at>statement_timestamp()-make_interval(days=>sqlc.arg(window_days)::int)
  AND d.state<>'suppressed' AND d.outcome IS DISTINCT FROM 'exhausted'
  AND (o.payload->>'message_id')::uuid=ANY(sqlc.arg(messages)::uuid[]);
