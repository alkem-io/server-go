-- name: LinkedActorByKratosID :one
SELECT r.actor_id::uuid AS actor_id, COALESCE(r.email,'')::text AS email, COALESCE(r.email_verified,false)::boolean AS email_verified
FROM public.authz_identity_find(sqlc.arg(authentication_id)::uuid) r
WHERE r.entity_type::public.authz_entity_type='user'::public.authz_entity_type AND r.binding_state::text<>'deleted';

-- name: LookupIdentityUserByEmail :one
-- the language is the core.user_settings key
SELECT u.id, u.email, u.first_name::text AS first_name, u.last_name::text AS last_name, u.phone,
       COALESCE(settings.language,'')::text AS language, u.status,
       b.kratos_identity_id, (b.actor_id IS NOT NULL)::boolean AS has_kratos_identity
FROM "user" u
LEFT JOIN (SELECT actor_id, external_id::uuid AS kratos_identity_id FROM identity_binding WHERE provider='kratos' AND state<>'deleted') b ON b.actor_id=u.id
LEFT JOIN LATERAL (SELECT a.value->>'language' AS language FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=u.id AND t.namespace='core' AND t.name='user_settings') settings ON true
WHERE u.email=sqlc.arg(email);

-- name: LookupIdentityUserByKratosID :one
-- the language is the core.user_settings key
SELECT u.id, u.email, u.first_name::text AS first_name, u.last_name::text AS last_name, u.phone,
       COALESCE(settings.language,'')::text AS language, u.status,
       b.kratos_identity_id, (b.actor_id IS NOT NULL)::boolean AS has_kratos_identity
FROM "user" u
LEFT JOIN (SELECT actor_id, external_id::uuid AS kratos_identity_id FROM identity_binding WHERE provider='kratos' AND state<>'deleted') b ON b.actor_id=u.id
LEFT JOIN LATERAL (SELECT a.value->>'language' AS language FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=u.id AND t.namespace='core' AND t.name='user_settings') settings ON true
WHERE b.kratos_identity_id=sqlc.arg(authentication_id)::uuid;

-- name: IdentityProjection :one
SELECT u.id, u.email, u.email_verified, u.terms, u.password_credential_updated_at,
       b.external_id
FROM "user" u JOIN identity_binding b ON b.actor_id=u.id AND b.provider='kratos' AND b.state<>'deleted'
WHERE u.id=$1;

-- name: UpdateIdentityProjection :exec
UPDATE "user" SET email=$2,email_verified=$3,terms=$4,password_credential_updated_at=$5 WHERE id=$1;

-- name: IdentityID :one
SELECT external_id::uuid FROM identity_binding
WHERE actor_id=$1 AND provider='kratos' AND state<>'deleted';
