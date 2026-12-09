-- name: BindCapturedIdentity :one
INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at,provider_confirmed)
VALUES (sqlc.arg(actor_id)::uuid,'kratos',(sqlc.arg(external_id)::uuid)::text,'bound',transaction_timestamp(),true)
ON CONFLICT DO NOTHING
RETURNING actor_id;
