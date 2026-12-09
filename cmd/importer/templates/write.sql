INSERT INTO entity(id,parent_id,entity_type,handle,authoring_scope_id,created_by,created_at,updated_at)
 SELECT t.id,t.parent_id,'template',t.handle,t.id,m.entity_id,t.created_at,t.updated_at
 FROM import_b_template t CROSS JOIN entity_marker m WHERE t.refusal IS NULL AND m.name='legacy-unrecorded-creator';
INSERT INTO template(id,kind,settings,updated_at)
 SELECT id,native_kind,jsonb_strip_nulls(jsonb_build_object('level',level)),updated_at
 FROM import_b_template WHERE refusal IS NULL;
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by,updated_at)
 SELECT t.id,ty.id,to_jsonb(t.response_description),m.entity_id,t.updated_at FROM import_b_template t
 CROSS JOIN attribute_type ty CROSS JOIN entity_marker m
 WHERE t.refusal IS NULL AND t.kind='response_default' AND t.response_description IS NOT NULL
 AND (ty.namespace,ty.name)=('core','response_default') AND m.name='legacy-unrecorded-updater';
INSERT INTO choice_set(attribute_type_id,owner_entity_id,settings)
 SELECT ty.id,t.id,jsonb_build_object('selection',CASE t.cardinality WHEN 'single-select' THEN 'one' ELSE 'many' END)
 FROM import_b_template t CROSS JOIN attribute_type ty
 WHERE t.refusal IS NULL AND t.kind='classification' AND (ty.namespace,ty.name)=('core','classification');
INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT cs.id,v.value->>'label',v.ordinality-1,m.entity_id
 FROM import_b_template t JOIN choice_set cs ON cs.owner_entity_id=t.id
 CROSS JOIN LATERAL jsonb_array_elements(t.classification_values) WITH ORDINALITY v(value,ordinality)
 CROSS JOIN entity_marker m WHERE t.refusal IS NULL AND t.kind='classification' AND m.name='legacy-unrecorded-creator';
