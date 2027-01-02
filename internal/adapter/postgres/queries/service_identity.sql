-- name: ServiceActor :many
-- A service actor is a child of the platform (entity_type_allowed_hierarchy, enforced by entity_validate) and its agent
-- row carries its type (agent's (id,entity_type) foreign key), so the handle is read among the platform's children by
-- (parent_id, handle) under any statistics, and the agent row checks the rest.
SELECT e.id FROM entity e JOIN agent a ON a.id=e.id
WHERE e.parent_id=(SELECT platform_id()) AND e.handle=sqlc.arg(handle)::text AND a.entity_type='service_actor'
  AND a.kind::public.authz_entity_kind='service'::public.authz_entity_kind AND actor_active(a.id);
