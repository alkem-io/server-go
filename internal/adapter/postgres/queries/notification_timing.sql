-- name: ScheduleNotificationWindows :many
WITH plan AS MATERIALIZED (
    SELECT (v->>'recipient')::uuid AS recipient,v->>'state_key' AS state_key,v->>'mode' AS mode,
           (v->>'position')::int AS position,(v->>'outbox_id')::bigint AS outbox_id,
           (v->>'quiet')::int AS quiet,(v->>'max')::int AS max,t.id AS type_id
    FROM jsonb_array_elements(sqlc.arg(schedules)::jsonb) v
    CROSS JOIN attribute_type t
    WHERE t.namespace='core' AND t.name='notification_debounce' AND t.kind='actor_state'
), armed AS (
    INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
    SELECT p.recipient,p.recipient,p.type_id,p.state_key,jsonb_build_object('last_sent_at',statement_timestamp(),
              'quiet_until',statement_timestamp()+make_interval(secs=>p.quiet))
    FROM plan p WHERE p.mode='leading'
    ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET value=EXCLUDED.value,updated_at=now()
    WHERE (entity_actor_attribute.value->>'quiet_until')::timestamptz<=statement_timestamp()
    RETURNING actor_id,state_key
), pending AS (
    INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
    SELECT p.recipient,p.recipient,p.type_id,p.state_key,
           jsonb_build_object('pending_outbox_id',p.outbox_id,'first_pending_at',statement_timestamp(),
               'quiet_until',statement_timestamp()+make_interval(secs=>p.quiet))
    FROM plan p WHERE p.mode='digest'
    ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET
        value=jsonb_set(entity_actor_attribute.value,'{quiet_until}',to_jsonb(LEAST(
            (EXCLUDED.value->>'quiet_until')::timestamptz,
            (entity_actor_attribute.value->>'first_pending_at')::timestamptz+make_interval(secs=>(
                SELECT p.max FROM plan p WHERE p.recipient=EXCLUDED.actor_id AND p.state_key=EXCLUDED.state_key
            ))))),
        updated_at=now()
)
SELECT p.position FROM plan p JOIN armed a ON a.actor_id=p.recipient AND a.state_key=p.state_key;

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
