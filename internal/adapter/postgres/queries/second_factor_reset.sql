-- name: CutoffPlatformSessions :one
-- End earlier platform sign-ins only after the provider confirms the reset.
UPDATE identity_binding SET platform_sessions_not_before=statement_timestamp()
WHERE actor_id=sqlc.arg(actor_id)::uuid AND external_id=sqlc.arg(authentication_id)::uuid::text
 AND provider='kratos' AND state<>'deleted' AND EXISTS (SELECT FROM "user" WHERE id=sqlc.arg(actor_id)::uuid)
RETURNING platform_sessions_not_before::timestamptz AS cutoff;
