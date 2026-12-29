-- name: IdentityCaptureRead :one
SELECT r.actor_id::uuid AS actor_id,r.external_id::uuid AS external_id,
 r.binding_state::text AS binding_state,r.entity_type::public.authz_entity_type AS entity_type,
 COALESCE(r.parked_mode,'')::text AS parked_mode, COALESCE(r.email,'')::text AS email,
 COALESCE(r.email_verified,false)::boolean AS email_verified, COALESCE(r.terms,false)::boolean AS terms,
 r.password_cursor::timestamp AS password_cursor, (b.credential_types IS NOT NULL)::boolean AS projected,
 b.credential_types::text[] AS credential_types, b.oidc_providers::text[] AS oidc_providers, b.second_factors::text[] AS second_factors,
 b.capture_cursor AS capture_cursor
FROM public.authz_identity_rows(sqlc.arg(external_id)::uuid) r
LEFT JOIN public.identity_binding b ON b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text;

-- name: IdentityCaptureApply :execrows
UPDATE public."user" u
SET email=sqlc.arg(email)::text,email_verified=sqlc.arg(email_verified)::boolean,
 terms=sqlc.arg(terms)::boolean,password_credential_updated_at=sqlc.narg(password_cursor)::timestamp
FROM public.identity_binding b
JOIN public.entity e ON e.id=b.actor_id AND e.entity_type='user' AND e.authoring_scope_id IS NULL
WHERE u.id=b.actor_id AND b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text
 AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text
 AND b.state IN ('bound','unconfirmed')
 AND (u.password_credential_updated_at IS NULL OR u.password_credential_updated_at<=sqlc.narg(password_cursor)::timestamp);

-- name: IdentityCaptureApplyMethods :execrows
-- A projection writes the methods and the capture cursor only over those it read before it asked the provider: one that
-- another projection overtook matches no row and is retried, so neither a stale set nor a second-factor change is
-- written or told twice.
UPDATE public.identity_binding b SET credential_types=sqlc.arg(credential_types)::text[],
 oidc_providers=sqlc.arg(oidc_providers)::text[], second_factors=sqlc.arg(second_factors)::text[],
 capture_cursor=sqlc.narg(capture_cursor)::bigint
FROM public.entity e
WHERE e.id=b.actor_id AND e.entity_type='user' AND e.authoring_scope_id IS NULL
 AND b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text
 AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text AND b.state IN ('bound','unconfirmed')
 AND (b.credential_types,b.oidc_providers,b.second_factors,b.capture_cursor) IS NOT DISTINCT FROM
  (sqlc.narg(read_credential_types)::text[],sqlc.narg(read_oidc_providers)::text[],sqlc.narg(read_second_factors)::text[],
   sqlc.narg(read_capture_cursor)::bigint);

-- name: IdentityCaptureFact :execrows
INSERT INTO public.outbox(kind,aggregate_id,payload)
SELECT sqlc.arg(kind)::text,b.actor_id,sqlc.arg(payload)::jsonb
FROM public.identity_binding b
JOIN public.entity e ON e.id=b.actor_id AND e.entity_type='user' AND e.authoring_scope_id IS NULL
JOIN public."user" u ON u.id=b.actor_id
JOIN public.attribute_type d ON d.kind='outbox' AND d.namespace||'.'||d.name=sqlc.arg(kind)::text
WHERE b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text
 AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text
 AND b.state IN ('bound','unconfirmed')
 AND sqlc.arg(payload)::jsonb=public.outbox_event_facts(sqlc.arg(kind)::text,b.actor_id,sqlc.arg(payload)::jsonb);

-- name: IdentityCaptureReconcile :one
WITH binding AS MATERIALIZED (
 SELECT b.provider,b.external_id
 FROM public.identity_binding b
 WHERE b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text
  AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text
  AND b.state IN ('bound','unconfirmed')
), changed AS (
 UPDATE public.identity_binding b SET state=sqlc.arg(next_state)::text
 FROM binding WHERE b.provider=binding.provider AND b.external_id=binding.external_id
  AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text
  AND b.state<>sqlc.arg(next_state)::text
 RETURNING 1
)
SELECT (EXISTS(SELECT FROM changed) OR
 (sqlc.arg(next_state)::text=sqlc.arg(expected_state)::text AND EXISTS(SELECT FROM binding)))::boolean AS matched,
 (CASE WHEN sqlc.arg(read_audit_policy)::boolean AND EXISTS(SELECT FROM changed)
   THEN public.authz_identity_audit_policy() END)::jsonb AS audit_policy;

-- name: RetireIdentityCaptureBinding :execrows
UPDATE public.identity_binding b SET state='deleted',deleted_at=transaction_timestamp()
WHERE b.provider='kratos' AND b.external_id=(sqlc.arg(external_id)::uuid)::text
 AND b.actor_id=sqlc.arg(actor_id)::uuid AND b.state=sqlc.arg(expected_state)::text
 AND b.state IN ('bound','unconfirmed');

-- name: IdentityCaptureBindings :many
SELECT r.actor_id::uuid AS actor_id,r.external_id::uuid AS external_id,
 r.binding_state::text AS binding_state,r.entity_type::public.authz_entity_type AS entity_type,
 COALESCE(r.parked_mode,'')::text AS parked_mode
FROM public.authz_identity_bindings() r;

-- name: IdentityCaptureBinding :one
SELECT r.actor_id::uuid AS actor_id,r.external_id::uuid AS external_id,
 r.binding_state::text AS binding_state,r.entity_type::public.authz_entity_type AS entity_type,
 COALESCE(r.parked_mode,'')::text AS parked_mode
FROM public.authz_identity_find(sqlc.arg(external_id)::uuid) r;

-- name: IdentityCaptureBootstrap :one
SELECT COALESCE(completion.value #>> '{}', '')::text AS marker
FROM public.authz_identity_bootstrap_read() AS completion(value)
WHERE completion.value IS NOT NULL;

-- name: IdentityCaptureCompleteBootstrap :one
WITH declaration AS MATERIALIZED (
 SELECT id FROM public.attribute_type
 WHERE namespace='identity.capture' AND name='bootstrapped_at' AND kind='setting' AND governs='value'
  AND allowed_entity_types=ARRAY['platform'::public.authz_entity_type]
), written AS (
 INSERT INTO public.entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT public.platform_id(),id,sqlc.arg(marker)::jsonb,sqlc.arg(contributor)::uuid FROM declaration
 ON CONFLICT(entity_id,attribute_type_id) DO UPDATE
 SET value=EXCLUDED.value,updated_by=EXCLUDED.updated_by,updated_at=now()
 WHERE (entity_attribute.value#>>'{}')::timestamptz<sqlc.arg(walked)::timestamptz
)
SELECT EXISTS(SELECT FROM declaration)::boolean AS declared;

-- name: IdentityProvisionMatch :one
SELECT COALESCE(binding.state,'')::text AS binding_state,
 candidate.id AS user_id, COALESCE(candidate.status,'')::text AS user_status,
 (subject.authoring_scope_id IS NOT NULL)::boolean AS authoring,
 EXISTS(SELECT FROM identity_binding other
  WHERE other.actor_id=matching.id AND other.provider='kratos' AND other.state<>'deleted') AS has_live_binding
FROM (VALUES (1)) AS input
LEFT JOIN identity_binding binding ON binding.provider='kratos' AND binding.external_id=(sqlc.arg(external)::uuid)::text
LEFT JOIN "user" matching ON matching.email=sqlc.arg(email)::text AND binding.actor_id IS NULL
LEFT JOIN "user" candidate ON candidate.id=COALESCE(binding.actor_id,matching.id)
LEFT JOIN entity subject ON subject.id=candidate.id;
