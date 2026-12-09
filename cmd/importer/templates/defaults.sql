INSERT INTO template_default(owner_entity_id,slot,template_id)
 SELECT owner_id,slot,template_id FROM import_b_template_default
 WHERE refusal IS NULL AND template_id IS NOT NULL;
