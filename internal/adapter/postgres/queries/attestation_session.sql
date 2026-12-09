-- The trust gateway's session store over the pending attestation row.
-- The value is marshalled in Go and written whole; SQL only selects the row by its indexed keys.

-- name: OpenSigningSession :execrows
-- The journey opens on its attempt while that is pending, has no journey and is before its deadline.
UPDATE attestation SET session = sqlc.arg(session)
WHERE id = sqlc.arg(id) AND status = 'pending' AND session->'gateway' IS NULL AND (session->>'deadline')::timestamptz > statement_timestamp();

-- name: SigningSession :one
SELECT id, session FROM attestation
WHERE session IS NOT NULL AND session->>'correlationId' = sqlc.arg(correlation_id)::text AND session->'gateway' IS NOT NULL;

-- name: SigningSessionByState :one
SELECT id, session FROM attestation
WHERE session->'gateway'->>'OAuthState' <> '' AND session->'gateway'->>'OAuthState' = sqlc.arg(oauth_state)::text
  AND status = 'pending';

-- name: ConsumeSigningState :execrows
UPDATE attestation SET session = sqlc.arg(session)
WHERE session IS NOT NULL AND session->>'correlationId' = sqlc.arg(correlation_id)::text
  AND session->'gateway'->>'OAuthState' <> '' AND session->'gateway'->>'OAuthState' = sqlc.arg(oauth_state)::text
  AND status = 'pending' AND (session->>'deadline')::timestamptz > statement_timestamp();

-- name: WriteSigningSession :execrows
UPDATE attestation SET session = sqlc.arg(session)
WHERE session IS NOT NULL AND session->>'correlationId' = sqlc.arg(correlation_id)::text AND status = 'pending';

-- name: PublishSigningSession :one
-- The completed journey naming its result, written before the result's file row: the attestation first, then the bucket, the order a
-- document's deletion takes them in. An attempt that ended or went matches no row.
UPDATE attestation SET session = sqlc.arg(session)
WHERE session IS NOT NULL AND session->>'correlationId' = sqlc.arg(correlation_id)::text AND status = 'pending'
RETURNING entity_bucket(subject_entity_id)::uuid AS bucket_id, issuer_actor_id;
