UPDATE entity e SET created_at=s.created_at,updated_at=s.updated_at
FROM import_b_ai_server s WHERE e.id=s.target_id;
INSERT INTO entity(id,parent_id,entity_type,created_by,created_at,updated_at)
 SELECT p.id,s.id,'ai_persona',m.entity_id,p.created_at,p.updated_at
 FROM import_b_persona p CROSS JOIN entity s CROSS JOIN entity_marker m
 WHERE p.refusal IS NULL AND s.entity_type='ai_server' AND m.name='legacy-unrecorded-creator';
INSERT INTO ai_persona(id,engine,config,knowledge_ingested_at)
 SELECT id,engine,config,ingested_at FROM import_b_persona WHERE refusal IS NULL;
INSERT INTO secret(id,owner_entity_id,kind,ciphertext,created_at)
 SELECT secret_id,id,'api_key',decode(ciphertext,'hex'),created_at
 FROM import_b_persona WHERE refusal IS NULL AND secret_id IS NOT NULL;
INSERT INTO entity(id,parent_id,entity_type,handle,created_by,created_at,updated_at)
 SELECT id,parent_id,'virtual_contributor'::authz_entity_type,handle,m.entity_id,created_at,updated_at
 FROM import_b_vc CROSS JOIN entity_marker m WHERE refusal IS NULL AND m.name='legacy-unrecorded-creator'
 UNION ALL SELECT k.id,k.vc_id,'knowledge_base',NULL,m.entity_id,k.created_at,k.updated_at
 FROM import_b_kb k CROSS JOIN entity_marker m WHERE k.refusal IS NULL AND m.name='legacy-unrecorded-creator'
 UNION ALL SELECT a.id,platform_id(),'service_actor',a.handle,m.entity_id,a.created_at,a.updated_at
 FROM import_b_assistant a CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-creator';
INSERT INTO agent(id,entity_type,kind,ai_persona_id,knowledge_kind,knowledge_entity_id,listed,discovery_scope,status)
 SELECT v.id,'virtual_contributor','vc',v.persona_id,v.knowledge_kind,v.knowledge_entity_id,v.listed,v.scope,
  CASE WHEN p.ingested_at IS NULL THEN 'initializing' ELSE 'ready' END
 FROM import_b_vc v JOIN import_b_persona p ON p.id=v.persona_id WHERE v.refusal IS NULL;
INSERT INTO agent(id,entity_type,kind,listed,discovery_scope,status)
 SELECT id,'service_actor','assistant',false,'direct_link','ready' FROM import_b_assistant;
INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
 SELECT e.id,c.default_allowed_mime,(c.options#>>'{storage,default_bucket,max_file_size}')::bigint
 FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
 JOIN import_b_vc v ON e.id IN (v.id,v.kb_id) AND v.refusal IS NULL
 WHERE c.options#>'{storage,default_bucket}' IS NOT NULL;
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'virtual_contributor','who_may_read',ROW('string',NULL,NULL,who_may_read)::authz_scalar
 FROM import_b_vc WHERE refusal IS NULL
 UNION ALL SELECT v.id,f.entity_type,f.fact_id,CASE WHEN f.fact_id='contact' OR v.promote IS NULL THEN f.default_value
  ELSE ROW('boolean',v.promote,NULL,NULL)::authz_scalar END
 FROM import_b_vc v JOIN fact_type f ON f.entity_type='virtual_contributor' AND f.fact_id IN ('contact','promote') WHERE v.refusal IS NULL;
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT v.kb_id,'knowledge_base',f.fact_id,
  CASE WHEN f.fact_id='contents_visible' AND jsonb_typeof(v.contents_visible)='boolean'
   THEN ROW('boolean',v.contents_visible::boolean,NULL,NULL)::authz_scalar ELSE f.default_value END
 FROM import_b_vc v CROSS JOIN fact_type f WHERE v.refusal IS NULL AND f.entity_type='knowledge_base';
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT v.id,t.id,a.value,m.entity_id,v.updated_at FROM import_b_vc v
 CROSS JOIN LATERAL (VALUES ('vc_settings',jsonb_build_object('data_access_mode',v.data_access_mode,'interaction_modes',v.interaction_modes)),
  ('vc_platform_settings',jsonb_strip_nulls(jsonb_build_object('prompt_graph_editing_enabled',v.prompt_graph_editing_enabled))),
  ('knowledge_description',to_jsonb(v.knowledge_description))) a(name,value)
 JOIN attribute_type t ON (t.namespace,t.name)=('core',a.name) CROSS JOIN entity_marker m
 WHERE v.refusal IS NULL AND a.value IS NOT NULL AND m.name='legacy-unrecorded-updater';
INSERT INTO label(entity_id,value_id,sort_order,created_at)
 SELECT id,value_id,sort_order,created_at FROM import_b_assistant_capability WHERE value_id IS NOT NULL;
INSERT INTO import_entity_ids(source_table,source_id,target_id,owner_id)
 SELECT 'virtual_contributor',id,id,parent_id FROM import_b_vc WHERE refusal IS NULL
 UNION ALL SELECT 'knowledge_base',id,id,vc_id FROM import_b_kb WHERE refusal IS NULL
 UNION ALL SELECT 'virtual_assistant',id,id,platform_id() FROM import_b_assistant
 UNION ALL SELECT 'ai_persona',p.id,p.id,s.id FROM import_b_persona p CROSS JOIN entity s
  WHERE p.refusal IS NULL AND s.entity_type='ai_server'
 UNION ALL SELECT 'ai_server',id,target_id,platform_id() FROM import_b_ai_server;
INSERT INTO import_profile_source(entity_id,profile_id)
 SELECT id,profile_id FROM import_b_vc WHERE refusal IS NULL
 UNION ALL SELECT id,profile_id FROM import_b_kb WHERE refusal IS NULL
 UNION ALL SELECT id,profile_id FROM import_b_assistant WHERE profile_id IS NOT NULL;
