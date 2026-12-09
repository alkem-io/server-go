-- name: ActorKind :one
-- The registry facts a generic actor write needs: the entity type, the specialization table that holds the identity
-- columns, and the identity fields the kind declares writable (field name -> column).
SELECT e.entity_type, c.specialization_table, COALESCE(c.options->'identity_fields', '{}'::jsonb)::jsonb AS identity_fields
FROM entity e JOIN entity_type_config c USING(entity_type)
WHERE e.id=sqlc.arg(id) AND c.is_actor;
