-- name: InsertOutbox :exec
INSERT INTO outbox(kind, aggregate_id, payload, correlation_id, trace_parent)
SELECT (sqlc.arg(kinds)::text[])[event.position::int],event.aggregate_id,
       (sqlc.arg(payloads)::jsonb[])[event.position::int],sqlc.narg(correlation_id)::uuid,
       sqlc.narg(trace_parent)::text
FROM unnest(sqlc.arg(subjects)::uuid[]) WITH ORDINALITY AS event(aggregate_id,position)
ORDER BY event.position;

-- name: PendingOutbox :many
SELECT id, redelivery, kind, aggregate_id, payload, created_at, correlation_id, trace_parent
FROM outbox WHERE published_at IS NULL ORDER BY id LIMIT $1;

-- name: MarkOutboxPublished :execrows
UPDATE outbox SET published_at = clock_timestamp()
WHERE id = $1 AND redelivery = $2 AND published_at IS NULL;

-- name: ExpirePublishedOutbox :many
-- A sweep removes at most 1000 due rows, found by one read of the retained kinds' expired range in idx_outbox_published
-- (#62): the index bounds each kind by the latest cutoff of any kind, and each row's own kind cutoff and intake flag come
-- from its kind's position in the policy arrays. Every due row goes in some sweep, so the batch takes them in no order. A row whose notification intake never completed was given up and returns for
-- its abandonment audit; the normal expiry of a delivered event writes none (#413).
WITH due AS MATERIALIZED (
    SELECT o.id,o.redelivery,
        (sqlc.arg(notification_intake)::boolean[])[array_position(sqlc.arg(kinds)::text[],o.kind)] AS notification_intake
    FROM outbox o
    WHERE o.kind=ANY(sqlc.arg(kinds)::text[]) AND o.published_at IS NOT NULL
      AND o.published_at<=statement_timestamp()-make_interval(secs=>(SELECT min(a) FROM unnest(sqlc.arg(age_seconds)::bigint[]) a))
      AND o.published_at<=statement_timestamp()-make_interval(secs=>(sqlc.arg(age_seconds)::bigint[])[array_position(sqlc.arg(kinds)::text[],o.kind)])
    LIMIT 1000
), deleted AS (
    DELETE FROM outbox o USING due d
    WHERE o.id=ANY(ARRAY(SELECT id FROM due)) AND o.id=d.id AND o.redelivery=d.redelivery AND o.published_at IS NOT NULL
    RETURNING o.id,o.redelivery,o.kind,o.aggregate_id,o.payload,o.created_at,o.correlation_id,o.trace_parent,
              d.notification_intake AND NOT o.notification_intake_complete AS abandoned
)
SELECT id,redelivery,kind,aggregate_id,payload,created_at,correlation_id,trace_parent FROM deleted
WHERE abandoned;

-- name: StampOutboxAuthoring :many
SELECT outbox_event_facts(k.kind,s.subject,p.payload,sqlc.narg(authoring)::boolean)::jsonb AS payload
FROM unnest(sqlc.arg(subjects)::uuid[]) WITH ORDINALITY AS s(subject,position)
JOIN unnest(sqlc.arg(payloads)::jsonb[]) WITH ORDINALITY AS p(payload,position) USING(position)
JOIN unnest(sqlc.arg(kinds)::text[]) WITH ORDINALITY AS k(kind,position) USING(position)
ORDER BY s.position;

-- name: InsertDeadLetter :exec
INSERT INTO audit_entry(id,category,action,subject_id,initiator_id,effective_actor_id,payload)
VALUES (sqlc.arg(id),'outbox','dead_letter',sqlc.narg(subject_id)::uuid,sqlc.arg(initiator_id)::uuid,
 sqlc.arg(effective_actor_id)::uuid,sqlc.arg(payload)::jsonb) ON CONFLICT (id) DO NOTHING;

-- name: AbandonOutbox :execrows
WITH deleted AS (
    DELETE FROM outbox o
    WHERE o.id = sqlc.arg(outbox_id) AND o.redelivery = sqlc.arg(redelivery) AND o.published_at IS NULL
    RETURNING o.aggregate_id
)
INSERT INTO audit_entry(id, category, action, subject_id, payload, initiator_id, effective_actor_id)
SELECT sqlc.arg(audit_id)::uuid, 'outbox', 'abandoned', deleted.aggregate_id, sqlc.arg(payload)::jsonb,
       sqlc.arg(initiator_id)::uuid, sqlc.arg(effective_actor_id)::uuid
FROM deleted
ON CONFLICT (id) DO NOTHING;

-- name: InsertOutboxAbandonment :exec
INSERT INTO audit_entry(id,category,action,subject_id,payload,initiator_id,effective_actor_id)
VALUES (sqlc.arg(id), 'outbox', 'abandoned', sqlc.arg(subject_id)::uuid, sqlc.arg(payload),
        sqlc.arg(initiator_id)::uuid, sqlc.arg(effective_actor_id)::uuid)
ON CONFLICT (id) DO NOTHING;

-- name: CurrentOutboxAttempts :many
WITH attempts AS MATERIALIZED (
 -- the requested rows, read once by their keys (#62)
 SELECT id, redelivery, kind FROM outbox WHERE id=ANY(sqlc.arg(ids)::bigint[])
)
SELECT id, redelivery FROM attempts
WHERE kind=ANY(ARRAY(
 SELECT DISTINCT k.kind
 FROM (
  -- A qualified kind can contain dots on either side of the namespace separator.
  SELECT kind, generate_series(1,length(kind)) AS pos FROM (SELECT DISTINCT kind FROM attempts) kinds
 ) k
 CROSS JOIN LATERAL (
  SELECT id FROM attribute_type
  WHERE namespace=left(k.kind,k.pos-1) AND name=substr(k.kind,k.pos+1) AND kind='outbox' OFFSET 0
 ) declaration
 WHERE substr(k.kind,k.pos,1)='.'
));
