WITH mapped(family,source_id,owner) AS (
 SELECT source_table,source_id,target_id FROM import_entity_ids
 UNION SELECT 'profile',profile_id,entity_id FROM import_profile_source
 UNION SELECT 'platform',$1::uuid,$2::uuid
)
SELECT COALESCE(jsonb_agg(jsonb_build_object('family',family,'source_id',source_id,'owner',owner,'bucket',entity_bucket(owner),'owner_type',e.entity_type)),'[]')
FROM mapped JOIN entity e ON e.id=mapped.owner;
