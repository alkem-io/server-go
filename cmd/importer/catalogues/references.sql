INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
 SELECT owner_id,target_id,'item',sort_order FROM import_b_hub_item WHERE refusal IS NULL;
