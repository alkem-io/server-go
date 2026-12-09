-- name: ReadSpaceStages :many
-- Stored core.stage choices and policy for the selected, readable fields.
WITH stage_sets AS MATERIALIZED (
 SELECT s.id AS owner,s.current_stage_id,cs.id AS set_id,
  CASE WHEN s.id=ANY(sqlc.arg(policy_owners)::uuid[]) THEN cs.settings END::jsonb AS policy_settings
 FROM attribute_type t JOIN choice_set cs ON cs.attribute_type_id=t.id
  AND COALESCE(cs.owner_entity_id,'00000000-0000-0000-0000-000000000000')=ANY(sqlc.arg(owners)::uuid[])
 JOIN space s ON s.id=cs.owner_entity_id
 WHERE t.namespace='core' AND t.name='stage'
)
SELECT s.owner,NULL::uuid AS id,NULL::text AS value,NULL::text AS description,
 NULL::integer AS sort_order,NULL::jsonb AS settings,false AS current,s.policy_settings
FROM stage_sets s WHERE s.owner=ANY(sqlc.arg(policy_owners)::uuid[])
UNION ALL
SELECT s.owner,c.id,c.value,c.description,c.sort_order,c.settings,
 ((c.id=s.current_stage_id) IS TRUE)::boolean,NULL::jsonb
FROM stage_sets s CROSS JOIN LATERAL (
 SELECT c.id,c.value,c.description,c.sort_order,c.settings FROM choice c
 WHERE c.choice_set_id=s.set_id AND (s.owner=ANY(sqlc.arg(list_owners)::uuid[]) OR c.id=s.current_stage_id)
 OFFSET 0
) c
WHERE s.owner=ANY(sqlc.arg(list_owners)::uuid[]) OR s.owner=ANY(sqlc.arg(current_owners)::uuid[]);
