-- name: ServiceActor :many
SELECT e.id FROM entity e JOIN agent a ON a.id=e.id
WHERE e.handle=sqlc.arg(handle)::text AND e.entity_type='service_actor'
  AND a.kind::public.authz_entity_kind='service'::public.authz_entity_kind AND actor_active(e.id);
