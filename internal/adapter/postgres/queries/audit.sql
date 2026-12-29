-- name: AuditCategoryPolicy :one
SELECT (options->'audit_categories'->sqlc.arg(category)::text)::jsonb AS policy
FROM entity_type_config WHERE entity_type='platform';

-- name: AppendAuditEntry :one
INSERT INTO audit_entry (id, category, action, subject_id, initiator_id, effective_actor_id, initiator_role, outcome, correlation_id, payload)
VALUES (COALESCE(sqlc.narg(fixed_id)::uuid,uuidv7()),sqlc.arg(category), sqlc.arg(action), sqlc.narg(subject_id)::uuid, sqlc.arg(initiator_id)::uuid,
 sqlc.arg(effective_actor_id)::uuid, sqlc.narg(initiator_role)::text,
 sqlc.narg(outcome)::text, sqlc.narg(correlation_id)::uuid, sqlc.arg(payload)::jsonb)
ON CONFLICT (id) DO NOTHING
RETURNING id, category, action, subject_id, initiator_id, initiator_role, outcome, correlation_id, payload, created_at, effective_actor_id;

-- name: BeginAuditIntent :one
WITH identity AS MATERIALIZED (SELECT uuidv7() AS id)
INSERT INTO audit_entry (id, category, action, subject_id, initiator_id, effective_actor_id, initiator_role, outcome, correlation_id, payload)
SELECT id, sqlc.arg(category), sqlc.arg(action), sqlc.narg(subject_id)::uuid,
 sqlc.arg(initiator_id)::uuid, sqlc.arg(effective_actor_id)::uuid,
 sqlc.narg(initiator_role)::text, 'requested', id, sqlc.arg(payload)::jsonb
FROM identity
RETURNING id, created_at;

-- name: AuditEntryByID :one
SELECT *
FROM audit_entry WHERE id=$1;

-- name: AuditHasOutcome :one
SELECT EXISTS(SELECT 1 FROM audit_entry WHERE category=sqlc.arg(category)::text
 AND action=sqlc.arg(action)::text AND correlation_id=sqlc.arg(correlation)::uuid
 AND outcome=sqlc.arg(outcome)::text)::boolean AS present;

-- name: GetAuditBySubject :many
SELECT *
FROM audit_entry
WHERE subject_id = sqlc.arg('subject') AND category = sqlc.arg('category')
  AND (sqlc.narg('before')::timestamptz IS NULL OR created_at < sqlc.narg('before')::timestamptz)
ORDER BY created_at DESC
LIMIT sqlc.arg('limit');

-- name: AuditLatestEmailChangeSettlement :one
-- the subject's newest email change that completed, or that failed with the provider holding the new address unverified
SELECT *
FROM audit_entry
WHERE subject_id = sqlc.arg('subject') AND category = 'email_change' AND action = 'email_change'
  AND (outcome = 'completed' OR outcome = 'failed' AND payload->>'outcome_detail' = 'provider_address_unverified')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: AuditHeldPlatformRole :one
SELECT COALESCE((
  SELECT c.role::text
  FROM credential c
  WHERE c.actor_id = sqlc.arg(actor)::uuid AND c.resource_id = platform_id()
    AND c.role::authz_relation = ANY(sqlc.arg(owners)::text[]::authz_relation[])
    AND (c.expires_at IS NULL OR c.expires_at > now())
  ORDER BY array_position(sqlc.arg(owners)::text[], c.role::text)
  LIMIT 1
), '')::text AS role;

-- name: AuditFirstCorrelated :one
SELECT *
FROM audit_entry
WHERE subject_id = sqlc.arg(subject)::uuid AND category = sqlc.arg(category)::text
  AND correlation_id = sqlc.arg(correlation)::uuid
ORDER BY created_at, id
LIMIT 1;
