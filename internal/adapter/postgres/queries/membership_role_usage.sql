-- name: MembershipRoleUsage :many
-- The one caller of membership_role_usage: holders of each role on the resource, counted per declaration.
SELECT r.role::text AS role, (CASE WHEN sqlc.arg(active_only)::boolean THEN (
  -- Inactive actors and expired credentials never satisfy a holder floor.
  SELECT count(DISTINCT c.actor_id) FROM credential c JOIN entity a ON a.id=c.actor_id
  WHERE c.resource_id=sqlc.arg(resource)::uuid AND c.role::text=r.role
   AND c.actor_id IS DISTINCT FROM sqlc.narg(exclude_actor)::uuid
   AND (s.scope='role' OR a.entity_type::text=sqlc.arg(actor_type)::text)
   AND (c.expires_at IS NULL OR c.expires_at>transaction_timestamp()) AND actor_active(a.id)
 ) ELSE public.membership_role_usage(sqlc.arg(resource)::uuid,r.role::public.authz_credential_role,
  sqlc.arg(actor_type)::text::public.authz_entity_type,s.scope::public.authz_count_scope,sqlc.arg(count_pending)::boolean,
  sqlc.narg(exclude_actor)::uuid,sqlc.narg(exclude_request)::uuid) END)::bigint AS holders
FROM unnest(sqlc.arg(roles)::text[]) WITH ORDINALITY AS r(role,n)
JOIN unnest(sqlc.arg(count_scopes)::text[]) WITH ORDINALITY AS s(scope,n) USING(n)
ORDER BY n;
