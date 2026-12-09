-- name: ReadOutboxReplayBatch :many
SELECT id,kind,redelivery,published_at,created_at,statement_timestamp()::timestamptz AS checked_at
FROM outbox WHERE id=ANY(sqlc.arg(ids)::bigint[]);

-- name: ReplayOutboxBatch :execrows
UPDATE outbox o SET redelivery=o.redelivery+1,published_at=NULL
FROM unnest(sqlc.arg(ids)::bigint[]) WITH ORDINALITY AS r(id,position)
JOIN unnest(sqlc.arg(letters)::uuid[]) WITH ORDINALITY AS d(letter,position) USING(position)
JOIN audit_entry a ON a.id=d.letter AND a.category='outbox' AND a.action='dead_letter'
WHERE o.id=r.id AND o.redelivery=(sqlc.arg(attempts)::smallint[])[r.position::int] AND o.published_at IS NOT NULL;
