INSERT INTO entity(id,parent_id,entity_type,handle,created_by,created_at,updated_at)
 SELECT c.id,c.parent_id,c.type,c.handle,m.entity_id,c.created_at,c.updated_at
 FROM import_b_catalogue c CROSS JOIN entity_marker m WHERE c.refusal IS NULL AND m.name='legacy-unrecorded-creator';
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT c.id,c.type,f.fact_id,CASE WHEN f.fact_id='promote' AND c.promote IS NOT NULL
  THEN ROW('boolean',c.promote,NULL,NULL)::authz_scalar ELSE f.default_value END
 FROM import_b_catalogue c JOIN fact_type f ON f.entity_type=c.type AND NOT (f.default_value IS NULL)
 WHERE c.refusal IS NULL;
INSERT INTO innovation_pack(id,listed,discovery_scope)
 SELECT id,listed,discovery_scope FROM import_b_catalogue WHERE refusal IS NULL AND type='innovation_pack';
INSERT INTO innovation_hub(id,subdomain,listed,discovery_scope)
 SELECT id,subdomain,listed,discovery_scope FROM import_b_catalogue WHERE refusal IS NULL AND type='innovation_hub';
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT c.id,t.id,jsonb_strip_nulls(jsonb_build_object('type',c.mode,
  'status_filter',CASE WHEN c.status_filter IS NOT NULL THEN jsonb_build_array(c.status_filter) END)),
  m.entity_id,c.updated_at FROM import_b_catalogue c
 CROSS JOIN attribute_type t CROSS JOIN entity_marker m
 WHERE c.refusal IS NULL AND c.type='innovation_hub' AND c.selection_refusal IS NULL
 AND (t.namespace,t.name)=('core','innovation_hub_settings') AND m.name='legacy-unrecorded-updater';
