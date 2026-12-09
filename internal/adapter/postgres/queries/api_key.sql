-- Read the declared live cap alongside the actor's current key count.
-- name: APIKeyCapacity :one
SELECT cfg.api_key_live_cap AS cap, (SELECT count(*) FROM api_key k WHERE k.actor_id=e.id
 AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at>now())) AS active_count
FROM entity e JOIN entity_type_config cfg USING(entity_type)
WHERE e.id=sqlc.arg(actor)::uuid AND cfg.is_actor AND actor_active(e.id);

-- name: InsertAPIKey :one
INSERT INTO api_key(actor_id,name,description,key_hash,scopes,expires_at)
VALUES(sqlc.arg(actor)::uuid,sqlc.arg(name)::text,sqlc.narg(description)::text,sqlc.arg(hash)::bytea,
 sqlc.arg(scopes)::text[],sqlc.narg(expires_at)::timestamptz)
RETURNING id,actor_id,name,description,scopes,created_at,expires_at,revoked_at,last_used_at,last_used_from_ip;

-- name: APIKey :one
SELECT id,actor_id,name,description,scopes,created_at,expires_at,revoked_at,last_used_at,last_used_from_ip
FROM api_key WHERE id=sqlc.arg(id)::uuid;

-- name: ListAPIKeys :many
SELECT id,actor_id,name,description,scopes,created_at,expires_at,revoked_at,last_used_at,last_used_from_ip
FROM api_key WHERE actor_id=sqlc.arg(actor)::uuid ORDER BY created_at DESC,id DESC;

-- name: RevokeAPIKey :one
UPDATE api_key SET revoked_at=now(),revoked_by=sqlc.arg(revoked_by)::uuid
WHERE id=sqlc.arg(id)::uuid AND revoked_at IS NULL RETURNING id,actor_id,name,description,scopes,created_at,expires_at,revoked_at,last_used_at,last_used_from_ip;

-- name: LiveAPIKey :one
SELECT id,actor_id,scopes FROM api_key WHERE key_hash=sqlc.arg(hash)::bytea AND revoked_at IS NULL
 AND (expires_at IS NULL OR expires_at>now());

-- name: MarkAPIKeyUsed :execrows
UPDATE api_key SET last_used_at=now(),last_used_from_ip=sqlc.narg(ip)::inet
WHERE id=sqlc.arg(id)::uuid AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>now());
