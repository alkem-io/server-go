-- name: OrganizationVerificationEdge :one
SELECT o.verification_state AS current_state,coalesce(t.to_state,'')::text AS next_state,
       coalesce(t.privilege::text,'')::text AS privilege,now()::timestamptz AS at,
       o.verification_requested_at,o.verified_at,o.verified_by
FROM organization o LEFT JOIN lifecycle_transition t
 ON t.kind=o.verification_machine AND t.from_state=o.verification_state AND t.event=sqlc.arg(event)::text
WHERE o.id=sqlc.arg(id)::uuid;

-- name: ApplyOrganizationVerification :execrows
WITH changed AS (
 UPDATE organization SET verification_state=sqlc.arg(next_state)::text,
  verification_requested_at=sqlc.narg(requested_at)::timestamptz,
  verified_at=sqlc.narg(verified_at)::timestamptz,verified_by=sqlc.narg(verified_by)::uuid
 WHERE id=sqlc.arg(id)::uuid AND verification_state=sqlc.arg(current_state)::text
 RETURNING id
)
UPDATE entity SET updated_at=now() WHERE id IN (SELECT id FROM changed);
