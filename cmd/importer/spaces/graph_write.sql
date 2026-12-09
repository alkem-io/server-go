INSERT INTO entity(id,parent_id,entity_type,handle,authoring_scope_id,created_by,created_at,updated_at)
 SELECT s.target_id,s.target_parent_id,'space',s.handle,s.authoring_scope_id,m.entity_id,s.created_at,s.updated_at
 FROM import_b_space s CROSS JOIN entity_marker m WHERE s.refusal IS NULL AND m.name='legacy-unrecorded-creator';
INSERT INTO space(id,account_id,sort_order,pinned,settings,updated_at)
 SELECT target_id,CASE WHEN source_table='space' AND parent_id IS NULL THEN account_id END,
  sort_order,pinned,settings,updated_at FROM import_b_space WHERE refusal IS NULL;
INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 SELECT s.target_id,'space',f.fact_id,f.machine,coalesce(CASE jsonb_typeof(s.facts->f.fact_id::text)
  WHEN 'boolean' THEN ROW('boolean',(s.facts->f.fact_id::text)::boolean,NULL,NULL)::authz_scalar
  WHEN 'string' THEN ROW('string',NULL,NULL,s.facts->>f.fact_id::text)::authz_scalar END,f.default_value)
 FROM import_b_space s JOIN fact_type f ON f.entity_type='space'
  AND (s.facts ? f.fact_id::text OR NOT(f.default_value IS NULL))
 WHERE s.refusal IS NULL;
INSERT INTO entity_reference(owner_entity_id,target_entity_id,role)
 SELECT target_id,account_id,'host' FROM import_b_space
 WHERE refusal IS NULL AND source_table='space' AND parent_id IS NULL;
INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
 SELECT s.target_id,c.default_allowed_mime,(c.options#>>'{storage,default_bucket,max_file_size}')::bigint
 FROM import_b_space s CROSS JOIN entity_type_config c WHERE s.refusal IS NULL AND c.entity_type='space';
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT source_table,id,target_id,target_parent_id FROM import_b_space WHERE refusal IS NULL;
INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT target_id,profile_id FROM import_b_space WHERE refusal IS NULL;
